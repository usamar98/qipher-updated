# Qipher Python SDK

Start an isolated Linux Lab for an AI agent. You can run Python and shell commands, work with files and open public URLs for apps. Qipher deletes the Lab when you stop it or its time runs out.

```bash
pip install https://app.qipher.xyz/qipher-lab.tar.gz
```

No dependencies — standard library only. Python 3.9+.

## Quickstart

1. Sign in to your connected Qipher dashboard with MetaMask and create an API key.
2. Set your API key and the URL of your Lab server in the environment. Replace the example values below.

   ```bash
   export LAB_API_URL=https://lab.example.com
   export LAB_API_KEY=sk_...
   ```

3. Run code in a Lab.

   ```python
   from qipher_lab import Lab

   with Lab.create() as lab:
       print(lab.run_code("1 + 1").text)   # 2
   ```

## Run Python

Use the `lab` object inside the `with` block above. Variables and imports persist between calls. Charts and tables come back as rich results.

```python
lab.run_code("import pandas as pd\ndf = pd.DataFrame({'x': [1, 2, 3]})")
ex = lab.run_code("print('rows:', len(df))\nint(df.x.sum())")
ex.text            # '6'  — the value of the last expression
ex.logs.stdout     # ['rows: 3\n']
ex.results         # [Result(text, html, png)] — DataFrames, matplotlib charts
ex.error           # ExecutionError(name, value, traceback), or None

lab.run_code("for i in range(3): print(i)", on_stdout=print)   # stream output
lab.restart_code_kernel()                                      # clear all state
```

## Run commands

```python
r = lab.commands.run("pip install requests && python3 -V", timeout=120, on_stdout=print)
r.exit_code, r.stdout, r.stderr
```

## Background commands

Servers, watchers and long jobs: `background=True` returns at once and the
command keeps running until it exits, is killed, hits `timeout` or the Lab
ends, even after your program exits. Recent output (up to 1 MB) is kept.

```python
h = lab.commands.run("python3 train.py", background=True, timeout=None)
h.pid
h.output().stdout              # output so far, without waiting
h.send_stdin("yes\n")          # eof=True closes stdin
r = h.wait(on_stdout=print)    # stream output until it exits -> CommandResult
h.kill()

lab.commands.list()            # [ProcessInfo(pid, cmd, started_at, exited, exit_code, error)]
h = lab.commands.connect(pid)  # e.g. from another program
lab.commands.kill(pid)
```

## Terminal (PTY)

A real interactive terminal: full-screen programs, colors, Ctrl+C and resizing.
Output arrives as raw bytes on a background thread.

```python
import sys
term = lab.pty.create(cols=120, rows=40, on_data=sys.stdout.buffer.write)
term.send_stdin("python3\n")
term.send_stdin("print(2 ** 10)\n")
term.send_stdin(b"\x04")          # Ctrl+D; b"\x03" is Ctrl+C
term.resize(100, 30)
term.send_stdin("exit\n")
term.wait()                       # exit code

lab.pty.list()                    # open terminals in this Lab (max 4)
term = lab.pty.connect(term_id, on_data=...)   # reattach; replays recent output
term.kill()
```

## Files

```python
lab.files.write("data/input.csv", "a,b\n1,2\n")   # relative paths start at /home/user
lab.files.read("data/input.csv")
lab.files.read("image.png", format="bytes")
lab.files.list("data")                            # [EntryInfo(name, path, type, size)]
lab.files.exists("data/input.csv")

# Watch a folder: on_event gets FilesystemEvent(name, type, is_dir) with
# type create | write | remove | rename | chmod, on a background thread.
handle = lab.files.watch_dir("data", lambda ev: print(ev.type, ev.name), recursive=True)
...
handle.stop()
lab.files.remove("data")
```

## Preview URLs

Any server listening inside the Lab gets a public HTTPS URL:

```python
lab.commands.run("python3 -m http.server 8000", background=True, timeout=None)
print(lab.get_url(8000))   # https://8000-<lab-id>.<domain>
```

## Lab lifecycle

```python
lab = Lab.create("code-interpreter", timeout=300, metadata={"user": "42"}, envs={"MY_VAR": "1"})
lab.set_timeout(600)              # reset the remaining lifetime to 10 minutes
lab.is_running()
Lab.list()                          # your running Labs
lab.close()                         # release the local connection and leave the Lab running
lab = Lab.connect(lab.lab_id)       # reconnect by ID
lab.kill()
```

`lab.close()` releases the calling thread's HTTP connection. You can keep using the same Lab object and it will reconnect on demand. Terminal and file-watch threads keep their own connections until their streams end. Use `lab.kill()` or a `with Lab.create() as lab:` block to stop the Lab and release the connection.

Templates: `code-interpreter` (Python with numpy, pandas, matplotlib, requests) and `base` (Python, git, curl).

## Configuration

| Setting | Argument | Environment variable | Default |
|---|---|---|---|
| API key | `api_key=` | `LAB_API_KEY` | Required |
| API URL | `api_url=` | `LAB_API_URL` | Required |

Use the server URL shown in your dashboard. Set both environment variables together. Explicit arguments take priority. The SDK still accepts the original pair of variables when neither new variable is present.

Failed API calls raise `LabError` with `.status` (HTTP status) and `.message`.

## License

Apache 2.0.
