"""Persistent Python kernel driven by envd.

Requests arrive as JSON lines on fd 3 ({"code": "..."}); events go out as
JSON lines on fd 4. Python-level stdout/stderr are captured as ordered
events; output written straight to fd 1/2 (subprocesses, C extensions) is
streamed by envd separately. Variables persist between executions, like a
notebook cell.

If ENVD_PREWARM names modules (comma-separated), they are imported in a
background thread so a later "import pandas" is instant, without making the
first executions wait for it.
"""

import ast
import base64
import io
import json
import os
import sys
import threading
import traceback

_requests = os.fdopen(3, "r", encoding="utf-8")
_events = os.fdopen(4, "w", encoding="utf-8")


_emit_lock = threading.Lock()
_prewarm = None  # the warm-up thread, while it runs


def _emit(**event):
    with _emit_lock:
        _events.write(json.dumps(event) + "\n")
        _events.flush()


class _Stream(io.TextIOBase):
    def __init__(self, name):
        self._name = name

    def writable(self):
        return True

    def write(self, s):
        if threading.current_thread() is _prewarm:
            return len(s)  # e.g. "building the font cache": not the user's output
        if s:
            _emit(type=self._name, data=s)
        return len(s)


def _result(value):
    event = {"type": "result", "text": repr(value)}
    for attr, key in (("_repr_html_", "html"), ("_repr_png_", "png")):
        method = getattr(value, attr, None)
        if method is None:
            continue
        try:
            rendered = method()
        except Exception:
            continue
        if rendered:
            event[key] = base64.b64encode(rendered).decode() if key == "png" else rendered
    return event


def _flush_figures():
    if _prewarm is not None and _prewarm.is_alive():
        return  # pyplot may be half-imported; user code cannot have used it yet
    plt = sys.modules.get("matplotlib.pyplot")
    if plt is None:
        return
    for num in plt.get_fignums():
        buf = io.BytesIO()
        plt.figure(num).savefig(buf, format="png", bbox_inches="tight")
        _emit(type="result", text="<Figure>", png=base64.b64encode(buf.getvalue()).decode())
    plt.close("all")


def display(value):
    """Send a rich result immediately, like IPython's display()."""
    _emit(**_result(value))


_namespace = {"__name__": "__main__", "display": display}


def _warm_up(modules):
    import importlib

    for name in modules:
        try:
            importlib.import_module(name)
        except Exception:
            pass


def _run(code):
    # Two threads importing the same module can see it half-initialized, so
    # code that imports anything waits for the warm-up (it needs it anyway).
    if _prewarm is not None and _prewarm.is_alive() and "import" in code:
        _prewarm.join()
    tree = ast.parse(code, "<cell>", "exec")
    last = None
    if tree.body and isinstance(tree.body[-1], ast.Expr):
        last = ast.Expression(tree.body.pop().value)
    exec(compile(tree, "<cell>", "exec"), _namespace)
    value = eval(compile(last, "<cell>", "eval"), _namespace) if last else None
    _flush_figures()
    if value is not None:
        _emit(**_result(value))


def main():
    global _prewarm
    sys.stdout = _Stream("stdout")
    sys.stderr = _Stream("stderr")
    modules = [m for m in os.environ.pop("ENVD_PREWARM", "").split(",") if m]
    if modules:
        _prewarm = threading.Thread(target=_warm_up, args=(modules,), name="prewarm", daemon=True)
        _prewarm.start()
    for line in _requests:
        try:
            _run(json.loads(line)["code"])
        except BaseException as exc:  # includes KeyboardInterrupt and SystemExit
            _emit(
                type="error",
                name=type(exc).__name__,
                value=str(exc),
                traceback="".join(traceback.format_exception(exc)),
            )
        _emit(type="end")


if __name__ == "__main__":
    main()
