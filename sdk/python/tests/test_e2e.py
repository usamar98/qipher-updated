"""End-to-end tests against a running Qipher server.

    LAB_API_URL=http://127.0.0.1:8080 LAB_API_KEY=... \
        python -m unittest discover -s sdk/python/tests -v
"""

import base64
import os
import threading
import time
import unittest
import urllib.error
import urllib.request

from qipher_lab import Lab, LabError

API_URL = os.environ.get("LAB_API_URL")


@unittest.skipUnless(API_URL and os.environ.get("LAB_API_KEY"), "set LAB_API_URL and LAB_API_KEY")
class EndToEnd(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        start = time.monotonic()
        cls.sbx = Lab.create("code-interpreter", timeout=120, metadata={"suite": "e2e"}, envs={"GREETING": "hi"})
        print(f"\nLab {cls.sbx.lab_id} created in {(time.monotonic() - start) * 1000:.0f} ms")

    @classmethod
    def tearDownClass(cls):
        cls.sbx.kill()

    def test_commands(self):
        streamed = []
        r = self.sbx.commands.run("echo $GREETING; echo err >&2; exit 2", on_stdout=streamed.append)
        self.assertEqual(r.stdout, "hi\n")
        self.assertEqual(r.stderr, "err\n")
        self.assertEqual(r.exit_code, 2)
        self.assertEqual("".join(streamed), "hi\n")
        self.assertEqual(self.sbx.commands.run("sleep 10", timeout=0.3).error, "timeout")

    def test_files(self):
        path = self.sbx.files.write("notes/hello.txt", "hello world")
        self.assertEqual(path, "/home/user/notes/hello.txt")
        self.assertEqual(self.sbx.files.read("notes/hello.txt"), "hello world")
        self.assertEqual([e.name for e in self.sbx.files.list("notes")], ["hello.txt"])
        self.sbx.files.remove("notes")
        self.assertFalse(self.sbx.files.exists("notes/hello.txt"))

    def test_watch_dir(self):
        self.sbx.files.make_dir("watched/src")
        seen, lock = [], threading.Lock()

        def on_event(ev):
            with lock:
                seen.append((ev.type, ev.name))

        def wait_for(item):
            deadline = time.monotonic() + 10
            while True:
                with lock:
                    if item in seen:
                        return
                self.assertLess(time.monotonic(), deadline, f"no {item} event; saw {seen}")
                time.sleep(0.05)

        handle = self.sbx.files.watch_dir("watched", on_event, recursive=True)
        self.sbx.files.write("watched/notes.txt", "hello")  # through the API
        wait_for(("create", "notes.txt"))
        self.sbx.commands.run("echo x > watched/src/app.py && mkdir watched/out && touch watched/out/result.csv")
        wait_for(("create", "src/app.py"))
        wait_for(("create", "out/result.csv"))  # a folder created after the watch started
        self.sbx.files.remove("watched/notes.txt")
        wait_for(("remove", "notes.txt"))
        handle.stop()
        count = len(seen)
        self.sbx.files.write("watched/after-stop.txt", "x")
        time.sleep(0.5)
        self.assertEqual(len(seen), count, "events delivered after stop()")

        with self.assertRaises(LabError) as ctx:
            self.sbx.files.watch_dir("no-such-dir", on_event)
        self.assertEqual(ctx.exception.status, 404)

    def test_run_code(self):
        self.sbx.run_code("import pandas as pd\ndf = pd.DataFrame({'x': [1, 2, 3]})")
        ex = self.sbx.run_code("print('rows:', len(df))\nint(df['x'].sum())")
        self.assertIsNone(ex.error)
        self.assertEqual("".join(ex.logs.stdout), "rows: 3\n")
        self.assertEqual(ex.text, "6")

        ex = self.sbx.run_code("df")
        self.assertIn("<table", ex.results[-1].html)

        ex = self.sbx.run_code("import matplotlib.pyplot as plt\nplt.plot([1, 2, 3])\nplt.title('demo')")
        pngs = [r.png for r in ex.results if r.png]
        self.assertEqual(len(pngs), 1)
        self.assertTrue(base64.b64decode(pngs[0]).startswith(b"\x89PNG"))

        ex = self.sbx.run_code("undefined_name")
        self.assertEqual(ex.error.name, "NameError")

    def test_preview_port(self):
        self.sbx.files.write("site/index.html", "<h1>hello from the Lab</h1>")
        server = self.sbx.commands.run("cd site && exec python3 -m http.server 3000", background=True, timeout=20)
        self.addCleanup(server.kill)
        host = self.sbx.get_host(3000)
        deadline = time.monotonic() + 10
        while True:
            req = urllib.request.Request(API_URL.rstrip("/") + "/index.html", headers={"Host": host})
            try:
                with urllib.request.urlopen(req, timeout=5) as resp:
                    self.assertIn(b"hello from the Lab", resp.read())
                    return
            except Exception as exc:
                if isinstance(exc, urllib.error.HTTPError):
                    exc.close()  # The preview can return 502 while the server starts.
                if time.monotonic() > deadline:
                    raise
                time.sleep(0.2)

    def test_background(self):
        start = time.monotonic()
        h = self.sbx.commands.run("echo started; read name; echo hello $name; sleep 0.3; exit 4", background=True)
        self.assertLess(time.monotonic() - start, 2)
        self.assertIn(h.pid, [p.pid for p in self.sbx.commands.list()])

        # A second handle (as from another program) sees the same process.
        again = self.sbx.commands.connect(h.pid)
        deadline = time.monotonic() + 10
        while "started" not in again.output().stdout:
            self.assertLess(time.monotonic(), deadline)
            time.sleep(0.05)
        h.send_stdin("agent\n", eof=True)
        streamed = []
        r = again.wait(on_stdout=streamed.append)
        self.assertEqual((r.stdout, r.exit_code), ("started\nhello agent\n", 4))
        self.assertEqual("".join(streamed), r.stdout)
        self.assertEqual(h.wait().exit_code, 4)  # output stays readable after exit

        long_running = self.sbx.commands.run("sleep 60", background=True, timeout=None)
        long_running.kill()
        info = next(p for p in self.sbx.commands.list() if p.pid == long_running.pid)
        self.assertEqual((info.exited, info.error), (True, "killed"))
        self.assertFalse(self.sbx.commands.kill(999999))
        with self.assertRaises(LabError):
            self.sbx.commands.connect(999999)

    def test_pty(self):
        screen, lock = bytearray(), threading.Lock()

        def on_data(b):
            with lock:
                screen.extend(b)

        def wait_for(text, timeout=10):
            deadline = time.monotonic() + timeout
            while True:
                with lock:
                    if text.encode() in screen:
                        return
                if time.monotonic() > deadline:
                    self.fail(f"terminal never showed {text!r}: {bytes(screen)!r}")
                time.sleep(0.05)

        term = self.sbx.pty.create(cols=100, rows=30, on_data=on_data)
        term.send_stdin("echo size=$(stty size)\n")
        wait_for("size=30 100")
        term.resize(120, 40)
        term.send_stdin("echo size=$(stty size)\n")
        wait_for("size=40 120")
        term.send_stdin("sleep 30; echo SLEPT\n")
        time.sleep(0.3)
        term.send_stdin(b"\x03")  # Ctrl+C
        term.send_stdin("echo interrupted\n")
        wait_for("interrupted\r\n")
        self.assertIn(term.id, [p["id"] for p in self.sbx.pty.list()])

        # A second viewer takes over and gets the recent output replayed.
        again = []
        term2 = self.sbx.pty.connect(term.id, on_data=again.append)
        term.wait(timeout=10)  # the first viewer's stream ends
        term2.send_stdin("exit 3\n")
        self.assertEqual(term2.wait(timeout=10), 3)
        self.assertIn(b"size=30 100", b"".join(again))
        self.assertNotIn(b"\nSLEPT", b"".join(again))  # only the echoed command line

        term3 = self.sbx.pty.create(cmd="sleep 60")
        term3.kill()
        self.assertIsNotNone(term3.wait(timeout=10))

    def test_connection_reuse(self):
        client = self.sbx._client
        if client._use_urllib:
            self.skipTest("a proxy is configured")
        self.sbx.run_code("1")
        sock = client._connection(60).sock
        self.assertIsNotNone(sock)
        for i in range(50):
            self.assertEqual(self.sbx.run_code(f"{i} * 2").text, str(i * 2))
        self.sbx.files.write("tmp.txt", "x")
        self.sbx.files.remove("tmp.txt")  # an empty 204 reply keeps the connection too
        self.assertIs(client._connection(60).sock, sock, "the connection was not reused")

        # A connection the server (or a proxy) has dropped is replaced.
        import socket
        sock.shutdown(socket.SHUT_RDWR)
        self.assertEqual(self.sbx.commands.run("echo again").stdout, "again\n")

        # A response abandoned half-way must not confuse the next request.
        self.sbx.files.write("big.txt", "x" * 2_000_000)
        with client.request("GET", self.sbx._envd("/files?path=big.txt")) as resp:
            resp.read(10)
        self.assertEqual(self.sbx.run_code("'ok'").text, "'ok'")

        # Releasing an idle connection must leave the Lab and its kernel running.
        self.sbx.run_code("connection_marker = 42")
        sock = client._connection(60).sock
        self.sbx.close()
        self.sbx.close()
        self.assertEqual(sock.fileno(), -1)
        self.assertEqual(self.sbx.run_code("connection_marker").text, "42")

    def test_timeout_and_errors(self):
        self.sbx.set_timeout(90)
        self.assertTrue(self.sbx.is_running())
        with self.assertRaises(LabError) as ctx:
            Lab.connect("doesnotexist1")
        self.assertEqual(ctx.exception.status, 404)


if __name__ == "__main__":
    unittest.main()
