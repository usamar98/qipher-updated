"""Python SDK for Qipher (standard library only)."""

from __future__ import annotations

import base64
import http.client
import json
import os
import socket
import threading
import urllib.error
import urllib.parse
import urllib.request
import weakref
from contextlib import closing
from dataclasses import dataclass, field
from typing import Callable, Iterator, Optional, Union

OutputHandler = Optional[Callable[[str], None]]


class LabError(Exception):
    """An API call failed."""

    def __init__(self, status: int, message: str):
        super().__init__(f"{status}: {message}")
        self.status = status
        self.message = message


@dataclass
class CommandResult:
    stdout: str
    stderr: str
    exit_code: int
    error: str = ""  # "timeout" or "canceled" when the command was killed


@dataclass
class EntryInfo:
    name: str
    path: str
    type: str  # file | dir | symlink | other
    size: int


@dataclass
class Result:
    """One rich output of run_code: the value of the last expression, a
    matplotlib figure, or something passed to display()."""

    text: str = ""
    html: str = ""
    png: str = ""  # base64-encoded PNG


@dataclass
class ExecutionError:
    name: str
    value: str
    traceback: str = ""


@dataclass
class Logs:
    stdout: list = field(default_factory=list)
    stderr: list = field(default_factory=list)


@dataclass
class Execution:
    results: list = field(default_factory=list)
    logs: Logs = field(default_factory=Logs)
    error: Optional[ExecutionError] = None

    @property
    def text(self) -> Optional[str]:
        """Text of the last result, usually the cell's final expression."""
        return self.results[-1].text if self.results else None


def _error_message(payload: bytes, reason: str) -> str:
    try:
        return json.loads(payload).get("error", reason)
    except (ValueError, AttributeError):
        return reason


class _Response:
    """An HTTP response on a kept-alive connection. Closing it before the
    body has been read to the end also closes the connection, so leftover
    bytes can never be mistaken for the next response."""

    def __init__(self, resp: http.client.HTTPResponse, conn: http.client.HTTPConnection):
        self._resp, self._conn = resp, conn
        self.status = resp.status

    def read(self, amt: Optional[int] = None) -> bytes:
        return self._resp.read(amt)

    def __iter__(self):
        return iter(self._resp)

    def close(self) -> None:
        try:
            if not self._resp.isclosed():  # not read to the end
                left = self._resp.length
                if left is not None and left <= 64 * 1024:
                    self._resp.read()  # e.g. an empty 204: cheaper to finish than to reconnect
                else:
                    self._conn.close()
        except BaseException:
            self._conn.close()
            raise
        finally:
            self._resp.close()

    def __enter__(self) -> "_Response":
        return self

    def __exit__(self, *exc) -> None:
        self.close()


# Errors that mean a reused connection had already been closed by the server
# (or a proxy) before it read the request, so sending again is safe.
_STALE = (http.client.RemoteDisconnected, BrokenPipeError, ConnectionResetError, ConnectionAbortedError)


def _shutdown_socket(sock) -> None:
    if sock is not None:
        try:
            sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass  # Already disconnected.


class _CachedConnection:
    """Own one thread's connection, including when an application thread exits."""

    def __init__(self, conn: http.client.HTTPConnection):
        self.conn = conn
        # The callback holds only the connection, never the owner or the Lab.
        self.close = weakref.finalize(self, self._release, conn, threading.get_ident())

    @staticmethod
    def _release(conn: http.client.HTTPConnection, owner: int) -> None:
        if threading.get_ident() != owner:
            # At interpreter exit a daemon may still hold the response's read
            # lock. Wake it before HTTPConnection.close() closes the buffer.
            _shutdown_socket(conn.sock)
        conn.close()


class _Client:
    def __init__(self, api_url: str, api_key: str):
        self.api_url = api_url.rstrip("/")
        self.api_key = api_key
        url = urllib.parse.urlsplit(self.api_url)
        self._https = url.scheme == "https"
        self._host, self._port, self._prefix = url.hostname, url.port, url.path
        # One kept-alive connection per thread: a new HTTPS connection costs
        # three network round trips, a reused one costs one. Behind a proxy,
        # fall back to urllib, which knows how to use it.
        self._local = threading.local()
        proxies = urllib.request.getproxies()
        self._use_urllib = bool(proxies.get(url.scheme)) and not urllib.request.proxy_bypass(url.hostname or "")

    def close(self) -> None:
        """Release only the calling thread's connection. Other streams stay open."""
        cached = getattr(self._local, "cached", None)
        if cached is not None:
            del self._local.cached
            cached.close()

    def _connection(self, timeout: Optional[float]) -> http.client.HTTPConnection:
        cached = getattr(self._local, "cached", None)
        if cached is None:
            connection = http.client.HTTPSConnection if self._https else http.client.HTTPConnection
            cached = self._local.cached = _CachedConnection(connection(self._host, self._port, timeout=timeout))
        conn = cached.conn
        conn.timeout = timeout
        if conn.sock is not None:
            conn.sock.settimeout(timeout)
        return conn

    def request(self, method: str, path: str, body=None, raw: Optional[bytes] = None, timeout: Optional[float] = 60):
        data, headers = None, {"X-API-Key": self.api_key}
        if raw is not None:
            data = raw
            headers["Content-Type"] = "application/octet-stream"
        elif body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if self._use_urllib:
            return self._urllib_request(method, path, data, headers, timeout)

        for attempt in range(2):
            conn = self._connection(timeout)
            reused = conn.sock is not None
            try:
                conn.request(method, self._prefix + path, body=data, headers=headers)
                resp = conn.getresponse()
                break
            except _STALE:
                conn.close()
                if not reused or attempt:
                    raise
            except BaseException:
                conn.close()
                raise
        if resp.status >= 400:
            with resp:
                payload = resp.read()
            raise LabError(resp.status, _error_message(payload, resp.reason))
        return _Response(resp, conn)

    def _urllib_request(self, method, path, data, headers, timeout):
        req = urllib.request.Request(self.api_url + path, data=data, method=method, headers=headers)
        try:
            return urllib.request.urlopen(req, timeout=timeout)
        except urllib.error.HTTPError as e:
            with e:
                raise LabError(e.code, _error_message(e.read(), e.reason)) from None

    def json(self, method: str, path: str, body=None, timeout: float = 60):
        with self.request(method, path, body, timeout=timeout) as resp:
            payload = resp.read()
            return json.loads(payload) if payload else None

    def stream(self, path: str, body, timeout: Optional[float]) -> Iterator[dict]:
        # The socket timeout is per read, so streams that print regularly can
        # run longer than it; the server enforces the real execution timeout.
        read_timeout = (timeout or 3600) + 30
        with self.request("POST", path, body, timeout=read_timeout) as resp:
            for line in resp:
                if line.strip():
                    yield json.loads(line)


def _collect(events: Iterator[dict], on_stdout: OutputHandler, on_stderr: OutputHandler) -> CommandResult:
    stdout, stderr, exit_code, error = [], [], -1, ""
    for ev in events:
        kind = ev.get("type")
        if kind == "stdout":
            stdout.append(ev["data"])
            if on_stdout:
                on_stdout(ev["data"])
        elif kind == "stderr":
            stderr.append(ev["data"])
            if on_stderr:
                on_stderr(ev["data"])
        elif kind == "exit":
            exit_code = ev.get("exit_code", -1)
            error = ev.get("error", "")
    return CommandResult("".join(stdout), "".join(stderr), exit_code, error)


@dataclass
class ProcessInfo:
    pid: int
    cmd: str
    started_at: str
    exited: bool
    exit_code: Optional[int] = None
    error: str = ""  # "timeout" or "killed"


class CommandHandle:
    """A command running in the background. It keeps running when this
    program exits; reconnect with lab.commands.connect(pid)."""

    def __init__(self, lab: "Lab", pid: int):
        self._sbx = lab
        self.pid = pid

    def _path(self, suffix: str = "") -> str:
        return self._sbx._envd(f"/process/{self.pid}{suffix}")

    def wait(self, on_stdout: OutputHandler = None, on_stderr: OutputHandler = None) -> CommandResult:
        """Wait for the command to finish. Recent output (up to 1 MB) is
        delivered first, then live output as it arrives."""
        with self._sbx._client.request("GET", self._path("/output"), timeout=None) as resp:
            return _collect((json.loads(line) for line in resp if line.strip()), on_stdout, on_stderr)

    def output(self) -> CommandResult:
        """The output so far, without waiting. exit_code is -1 while running."""
        with self._sbx._client.request("GET", self._path("/output?follow=0")) as resp:
            return _collect((json.loads(line) for line in resp if line.strip()), None, None)

    def send_stdin(self, data: Union[str, bytes], *, eof: bool = False) -> None:
        """Write to the command's stdin; eof=True closes it afterwards."""
        raw = data.encode() if isinstance(data, str) else data
        body = {"data": base64.b64encode(raw).decode(), "eof": eof}
        self._sbx._client.request("POST", self._path("/stdin"), body).close()

    def kill(self) -> None:
        """Kill the command and everything it started."""
        self._sbx.commands.kill(self.pid)

    def __repr__(self) -> str:
        return f"CommandHandle(pid={self.pid})"


class Commands:
    def __init__(self, lab: "Lab"):
        self._sbx = lab

    def run(
        self,
        cmd: str,
        *,
        background: bool = False,
        cwd: Optional[str] = None,
        envs: Optional[dict] = None,
        timeout: Optional[float] = 60,
        on_stdout: OutputHandler = None,
        on_stderr: OutputHandler = None,
    ) -> Union[CommandResult, CommandHandle]:
        """Run a shell command and wait for it. Output is streamed to the
        callbacks as it arrives. timeout=None means no limit.

        With background=True it returns a CommandHandle at once; the command
        keeps running (servers, watchers, long jobs) until it exits, is
        killed, hits `timeout` or the Lab ends. Pass the callbacks to
        handle.wait() instead."""
        body = {"cmd": cmd, "cwd": cwd or "", "env": envs or {}, "timeout_ms": int((timeout or 0) * 1000)}
        if background:
            info = self._sbx._client.json("POST", self._sbx._envd("/process/start"), body)
            return CommandHandle(self._sbx, info["pid"])
        return _collect(self._sbx._client.stream(self._sbx._envd("/process/run"), body, timeout), on_stdout, on_stderr)

    def list(self) -> list:
        """Background commands in this Lab, running and recently finished."""
        return [
            ProcessInfo(p["pid"], p["cmd"], p["started_at"], p["exited"], p.get("exit_code"), p.get("error", ""))
            for p in self._sbx._client.json("GET", self._sbx._envd("/process"))
        ]

    def connect(self, pid: int) -> CommandHandle:
        """A handle for a background command started earlier."""
        if not any(p.pid == pid for p in self.list()):
            raise LabError(404, f"process {pid} not found")
        return CommandHandle(self._sbx, pid)

    def kill(self, pid: int) -> bool:
        """Kill a background command. Returns False if it was not found."""
        try:
            self._sbx._client.request("DELETE", self._sbx._envd(f"/process/{pid}")).close()
            return True
        except LabError as e:
            if e.status == 404:
                return False
            raise


@dataclass
class FilesystemEvent:
    name: str  # path relative to the watched directory
    type: str  # create | write | remove | rename | chmod
    is_dir: bool = False


class WatchHandle:
    """A running watch_dir. Events are delivered on a background thread
    until stop() is called or the watched directory is removed."""

    def __init__(self, files: "Files", path: str, recursive: bool, on_event: Callable[[FilesystemEvent], None]):
        self._on_event = on_event
        self._resp = None
        self._stopped = False
        self._ready = threading.Event()
        self._done = threading.Event()
        self._error: Optional[BaseException] = None
        url = files._path("/files/watch", path) + ("&recursive=1" if recursive else "")
        threading.Thread(target=self._read, args=(files._sbx._client, url), name="watch", daemon=True).start()
        self._ready.wait()
        if self._error is not None:
            raise self._error

    def _read(self, client: "_Client", url: str) -> None:
        try:
            # No read timeout: keepalive events arrive every 30 s.
            with closing(client), client.request("GET", url, timeout=None) as resp:
                self._resp = resp
                for line in resp:
                    if not line.strip():
                        continue
                    ev = json.loads(line)
                    kind = ev.get("type")
                    if kind == "start":
                        self._ready.set()
                    elif kind == "fs" and not self._stopped:
                        self._on_event(FilesystemEvent(ev.get("name", ""), ev.get("op", ""), ev.get("dir", False)))
                    elif kind == "end":
                        break
        except BaseException as e:
            if not self._stopped:
                self._error = e
        finally:
            self._resp = None
            self._ready.set()
            self._done.set()

    def stop(self) -> None:
        """Stop watching. No events are delivered after this returns."""
        self._stopped = True
        _abort(self._resp)
        self._done.wait(5)

    def __enter__(self) -> "WatchHandle":
        return self

    def __exit__(self, *exc) -> None:
        self.stop()


def _abort(resp) -> None:
    """Shut down the socket under a streaming response, unblocking a thread
    that is reading it."""
    sock = None
    if isinstance(resp, _Response):
        sock = resp._conn.sock
    elif resp is not None:  # urllib fallback
        sock = getattr(getattr(getattr(resp, "fp", None), "raw", None), "_sock", None)
    _shutdown_socket(sock)


class Files:
    def __init__(self, lab: "Lab"):
        self._sbx = lab

    def _path(self, endpoint: str, path: str) -> str:
        return self._sbx._envd(endpoint) + "?path=" + urllib.parse.quote(path)

    def write(self, path: str, data: Union[str, bytes]) -> str:
        """Write a file, creating parent directories. Returns the absolute path."""
        raw = data.encode() if isinstance(data, str) else data
        with self._sbx._client.request("PUT", self._path("/files", path), raw=raw) as resp:
            return json.loads(resp.read())["path"]

    def read(self, path: str, format: str = "text") -> Union[str, bytes]:
        """Read a file as text (default) or bytes (format="bytes")."""
        with self._sbx._client.request("GET", self._path("/files", path)) as resp:
            data = resp.read()
        return data if format == "bytes" else data.decode()

    def list(self, path: str = ".") -> list:
        entries = self._sbx._client.json("GET", self._path("/files/list", path))
        return [EntryInfo(e["name"], e["path"], e["type"], e["size"]) for e in entries]

    def exists(self, path: str) -> bool:
        try:
            self._sbx._client.request("GET", self._path("/files", path)).close()
            return True
        except LabError as e:
            if e.status == 404:
                return False
            if e.status == 400:  # a directory
                return True
            raise

    def remove(self, path: str) -> None:
        self._sbx._client.request("DELETE", self._path("/files", path)).close()

    def make_dir(self, path: str) -> str:
        return self._sbx._client.json("POST", self._path("/files/mkdir", path))["path"]

    def watch_dir(
        self,
        path: str,
        on_event: Callable[[FilesystemEvent], None],
        *,
        recursive: bool = False,
    ) -> WatchHandle:
        """Call on_event for every change in a directory (and, with
        recursive=True, its subdirectories). Returns once the watch is
        active, so changes made after this call are not missed."""
        return WatchHandle(self, path, recursive, on_event)


class PtyHandle:
    """An interactive terminal in the Lab. Output is delivered to the
    on_data callback (raw bytes) from a background thread."""

    def __init__(self, lab: "Lab", info: dict, on_data: Optional[Callable[[bytes], None]]):
        self._sbx = lab
        self.id: str = info["id"]
        self.pid: int = info["pid"]
        self.exit_code: Optional[int] = None  # set once the process exits
        self._on_data = on_data
        self._done = threading.Event()
        self._error: Optional[BaseException] = None
        self._killed = False
        threading.Thread(target=self._read, name=f"pty-{self.id}", daemon=True).start()

    def _path(self, suffix: str = "") -> str:
        return self._sbx._envd(f"/pty/{self.id}{suffix}")

    def _read(self) -> None:
        try:
            # No read timeout: an idle terminal can be silent for a long time.
            client = self._sbx._client
            with closing(client), client.request("GET", self._path("/output"), timeout=None) as resp:
                for line in resp:
                    if not line.strip():
                        continue
                    ev = json.loads(line)
                    if ev.get("type") == "data" and self._on_data:
                        self._on_data(base64.b64decode(ev["data"]))
                    elif ev.get("type") == "exit":
                        self.exit_code = ev.get("exit_code", -1)
        except LabError as e:
            if e.status == 404 and self._killed:
                self.exit_code = -1  # killed before the output stream attached
            else:
                self._error = e
        except BaseException as e:  # surfaced by wait()
            self._error = e
        finally:
            self._done.set()

    def send_stdin(self, data: Union[str, bytes]) -> None:
        """Type into the terminal. Control keys are bytes, e.g. b"\\x03" for Ctrl+C."""
        raw = data.encode() if isinstance(data, str) else data
        body = {"data": base64.b64encode(raw).decode()}
        self._sbx._client.request("POST", self._path("/input"), body).close()

    def resize(self, cols: int, rows: int) -> None:
        self._sbx._client.request("POST", self._path("/resize"), {"cols": cols, "rows": rows}).close()

    def kill(self) -> None:
        """Kill the terminal's process group."""
        self._killed = True
        try:
            self._sbx._client.request("DELETE", self._path()).close()
        except LabError as e:
            if e.status != 404:
                raise

    def wait(self, timeout: Optional[float] = None) -> Optional[int]:
        """Wait for the process to exit and return its exit code. Raises
        TimeoutError if it is still running after `timeout` seconds."""
        if not self._done.wait(timeout):
            raise TimeoutError(f"pty {self.id} still running")
        if self._error is not None and self.exit_code is None:
            raise self._error
        return self.exit_code


class Pty:
    def __init__(self, lab: "Lab"):
        self._sbx = lab

    def create(
        self,
        cols: int = 80,
        rows: int = 24,
        *,
        on_data: Optional[Callable[[bytes], None]] = None,
        cmd: Optional[str] = None,
        cwd: Optional[str] = None,
        envs: Optional[dict] = None,
    ) -> PtyHandle:
        """Start a terminal running `cmd` (default: a login shell). At most 4
        terminals can be open per Lab."""
        body = {"cols": cols, "rows": rows, "cmd": cmd or "", "cwd": cwd or "", "env": envs or {}}
        return PtyHandle(self._sbx, self._sbx._client.json("POST", self._sbx._envd("/pty"), body), on_data)

    def connect(self, pty_id: str, *, on_data: Optional[Callable[[bytes], None]] = None) -> PtyHandle:
        """Reattach to a running terminal. Recent output (up to 64 KB) is
        replayed first; any other viewer is disconnected."""
        for info in self.list():
            if info["id"] == pty_id:
                return PtyHandle(self._sbx, info, on_data)
        raise LabError(404, f"pty {pty_id} not found")

    def list(self) -> list:
        return self._sbx._client.json("GET", self._sbx._envd("/pty"))


class Lab:
    """A running Lab. Use the object returned by create() as a
    context manager to kill it automatically."""

    def __init__(self, info: dict, client: _Client):
        self._client = client
        self.lab_id: str = info["sandbox_id"]
        self.template: str = info["template"]
        self.metadata: dict = info.get("metadata") or {}
        self.expires_at: str = info["expires_at"]
        self.commands = Commands(self)
        self.files = Files(self)
        self.pty = Pty(self)

    @staticmethod
    def _make_client(api_key: Optional[str], api_url: Optional[str]) -> _Client:
        # Read matching credentials together. Never send a key from one
        # configuration to a server chosen by the other configuration.
        prefix = "LAB" if "LAB_API_KEY" in os.environ or "LAB_API_URL" in os.environ else "SANDBOX"
        api_key = api_key or os.environ.get(f"{prefix}_API_KEY")
        api_url = api_url or os.environ.get(f"{prefix}_API_URL")
        if not api_key:
            raise ValueError("Pass api_key= or set LAB_API_KEY")
        if not api_url:
            raise ValueError("Pass api_url= or set LAB_API_URL")
        return _Client(api_url, api_key)

    @classmethod
    def _open(cls, client: _Client, method: str, path: str, **options) -> "Lab":
        # A successful Lab takes ownership of the client and reuses its connection.
        try:
            return cls(client.json(method, path, **options), client)
        except BaseException:
            client.close()
            raise

    @classmethod
    def create(
        cls,
        template: Optional[str] = None,
        *,
        timeout: int = 300,
        metadata: Optional[dict] = None,
        envs: Optional[dict] = None,
        api_key: Optional[str] = None,
        api_url: Optional[str] = None,
    ) -> "Lab":
        """Start a new Lab. timeout is its lifetime in seconds."""
        client = cls._make_client(api_key, api_url)
        body = {"template": template or "", "timeout": timeout, "metadata": metadata or {}, "env_vars": envs or {}}
        return cls._open(client, "POST", "/sandboxes", body=body, timeout=120)

    @classmethod
    def connect(cls, lab_id: str, *, api_key: Optional[str] = None, api_url: Optional[str] = None) -> "Lab":
        client = cls._make_client(api_key, api_url)
        return cls._open(client, "GET", f"/sandboxes/{lab_id}")

    @classmethod
    def list(cls, *, api_key: Optional[str] = None, api_url: Optional[str] = None) -> list:
        with closing(cls._make_client(api_key, api_url)) as client:
            labs = client.json("GET", "/sandboxes")
        for lab in labs:
            lab["lab_id"] = lab.pop("sandbox_id")
        return labs

    def _envd(self, path: str) -> str:
        return f"/sandboxes/{self.lab_id}/envd{path}"

    def run_code(
        self,
        code: str,
        *,
        timeout: Optional[float] = 300,
        on_stdout: OutputHandler = None,
        on_stderr: OutputHandler = None,
        on_result: Optional[Callable[[Result], None]] = None,
    ) -> Execution:
        """Run Python in the Lab's persistent kernel: variables and
        imports survive between calls, like notebook cells."""
        body = {"code": code, "timeout_ms": int((timeout or 0) * 1000)}
        execution = Execution()
        for ev in self._client.stream(self._envd("/code/run"), body, timeout):
            kind = ev.get("type")
            if kind == "stdout":
                execution.logs.stdout.append(ev["data"])
                if on_stdout:
                    on_stdout(ev["data"])
            elif kind == "stderr":
                execution.logs.stderr.append(ev["data"])
                if on_stderr:
                    on_stderr(ev["data"])
            elif kind == "result":
                result = Result(ev.get("text", ""), ev.get("html", ""), ev.get("png", ""))
                execution.results.append(result)
                if on_result:
                    on_result(result)
            elif kind == "error":
                execution.error = ExecutionError(ev.get("name", ""), ev.get("value", ""), ev.get("traceback", ""))
        return execution

    def restart_code_kernel(self) -> None:
        """Discard all run_code state (variables, imports)."""
        self._client.json("POST", self._envd("/code/restart"))

    def get_host(self, port: int) -> str:
        """Public host name for a port inside the Lab: <port>-<id>.<domain>."""
        domain = urllib.parse.urlparse(self._client.api_url).hostname
        return f"{port}-{self.lab_id}.{domain}"

    def get_url(self, port: int) -> str:
        scheme = urllib.parse.urlparse(self._client.api_url).scheme
        return f"{scheme}://{self.get_host(port)}"

    def set_timeout(self, seconds: int) -> None:
        """Reset the Lab's remaining lifetime to `seconds` from now."""
        info = self._client.json("POST", f"/sandboxes/{self.lab_id}/timeout", {"timeout": seconds})
        self.expires_at = info["expires_at"]

    def is_running(self) -> bool:
        try:
            self._client.json("GET", f"/sandboxes/{self.lab_id}")
            return True
        except LabError as e:
            if e.status == 404:
                return False
            raise

    def close(self) -> None:
        """Close this thread's connection without stopping the Lab. Later calls reconnect."""
        self._client.close()

    def kill(self) -> None:
        try:
            self._client.request("DELETE", f"/sandboxes/{self.lab_id}").close()
        except LabError as e:
            if e.status != 404:
                raise
        finally:
            self.close()

    def __enter__(self) -> "Lab":
        return self

    def __exit__(self, *exc) -> None:
        self.kill()

    def __repr__(self) -> str:
        return f"Lab(id={self.lab_id!r}, template={self.template!r}, expires_at={self.expires_at!r})"
