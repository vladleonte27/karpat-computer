"""kc: pre-authenticated helper for karpat-computer Server-Side Code Mode.

Injected into every computer_run_script run. Talks to the local daemon's /cmd
endpoint over loopback with the stdlib only (urllib + json).

    r = kc.open("https://news.ycombinator.com")
    page = kc.read(max_chars=8000)
    obs = kc.observe(mode="both")
    kc.do([{"cmd": "fill", "ref": "e3", "text": "hi", "enter": True}])
    kc.swarm_spawn("scout-1", mode="browser")
    results = kc.parallel(lambda u: kc.swarm_cmd("scout-1", "open", u), urls)

Every call returns a Result (a dict with .ok / .out / .data). Only what the
script prints reaches the model.

CLI (bash scripts): kc <cmd> [args...] [--opts '{"k": "v"}']
"""

import builtins
import json
import os
import sys
import urllib.error
import urllib.request

__all__ = [
    "Result", "KCError", "cmd", "call", "ping", "status", "open", "observe", "read",
    "do", "click", "fill", "press", "wait", "sh", "vault_login", "memory_store",
    "memory_recall", "swarm_capacity", "swarm_list", "swarm_spawn", "swarm_cmd",
    "swarm_stop", "parallel",
]

URL = os.environ.get("KC_URL", "http://127.0.0.1:7700").rstrip("/")
_TOKEN = os.environ.get("KC_TOKEN", "")
TIMEOUT = float(os.environ.get("KC_SCRIPT_TIMEOUT", "300") or 300)


class KCError(Exception):
    pass


class Result(dict):
    @property
    def ok(self):
        return bool(self.get("ok"))

    @property
    def out(self):
        return self.get("out") or ""

    @property
    def data(self):
        return self.get("data") or {}

    def check(self):
        """Raise KCError if the command failed, else return self."""
        if not self.ok:
            raise KCError(self.out)
        return self

    def __str__(self):
        return self.out


def cmd(name, *args, **opts):
    """Run any karpat-computer /cmd verb: kc.cmd('ping'), kc.cmd('exec', 'ls -la')."""
    body = {"cmd": name}
    if args:
        body["args"] = [str(a) for a in args]
    opts = {k: v for k, v in opts.items() if v is not None}
    if opts:
        body["opts"] = opts
    req = urllib.request.Request(
        URL + "/cmd",
        data=json.dumps(body).encode("utf-8"),
        headers={"Content-Type": "application/json", "X-Karpat-Token": _TOKEN},
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
            return Result(json.loads(resp.read().decode("utf-8", "replace")))
    except urllib.error.HTTPError as e:
        try:
            return Result(json.loads(e.read().decode("utf-8", "replace")))
        except Exception:
            return Result(ok=False, out="HTTP %d from karpat-computer" % e.code)
    except Exception as e:  # connection refused, timeout...
        return Result(ok=False, out="kc transport error: %s" % e)


call = cmd


def ping():
    return cmd("ping")


def status():
    return cmd("status")


def open(url, **opts):  # noqa: A001 - mirrors the computer_open verb
    return cmd("open", url, **opts)


def observe(mode="refs", **opts):
    return cmd("observe", mode=mode, **opts)


def read(max_chars=4000, **opts):
    return cmd("read", max_chars, **opts)


def do(steps, **opts):
    return cmd("do", steps=list(steps), **opts)


def click(ref, **opts):
    return cmd("click", ref, **opts)


def fill(ref, text, enter=False, **opts):
    return cmd("fill", ref, text, enter=bool(enter), **opts)


def press(key, **opts):
    return cmd("press", key, **opts)


def wait(text, **opts):
    return cmd("wait", text, **opts)


def sh(command, **opts):
    """Shell command through the daemon (policy-checked, logged)."""
    return cmd("exec", command, **opts)


def vault_login(item=None, submit=None):
    if item:
        return cmd("vault_login", item, submit=submit)
    return cmd("vault_login", submit=submit)


def memory_store(key, value, scope=None, tags=None):
    return cmd("memory_store", key=key, value=value, scope=scope, tags=tags)


def memory_recall(query="", scope=None, limit=None):
    return cmd("memory_recall", query=query, scope=scope, limit=limit)


def swarm_capacity():
    return cmd("swarm_capacity")


def swarm_list():
    return cmd("swarm_list")


def swarm_spawn(name, mode=None, url=None):
    return cmd("swarm_spawn", name=name, mode=mode, url=url)


def swarm_cmd(name, verb, *args, **opts):
    """Run a verb on a swarm worker: kc.swarm_cmd('scout-1', 'open', 'https://...')."""
    payload = {"name": name, "cmd": verb}
    if args:
        payload["args"] = [str(a) for a in args]
    opts = {k: v for k, v in opts.items() if v is not None}
    if opts:
        payload["opts"] = opts
    return cmd("swarm_cmd", **payload)


def swarm_stop(name):
    return cmd("swarm_stop", name=name)


def parallel(fn, items, workers=8):
    """Map fn over items on a thread pool (e.g. one swarm worker per item); keeps order."""
    from concurrent.futures import ThreadPoolExecutor

    items = list(items)
    if not items:
        return []
    with ThreadPoolExecutor(max_workers=max(1, min(int(workers), len(items)))) as ex:
        return list(ex.map(fn, items))


def _format_user_traceback(exc):
    import traceback

    if isinstance(exc, SyntaxError):
        lines = traceback.format_exception_only(type(exc), exc)
        return "".join(lines).rstrip()
    tb = exc.__traceback__
    frames = traceback.extract_tb(tb)
    # Strip internal kc.py harness frames so errors start cleanly in user script.py.
    user_frames = []
    seen_script = False
    for fr in frames:
        if fr.filename == "script.py":
            seen_script = True
        if seen_script or not fr.filename.endswith("kc.py"):
            user_frames.append(fr)
    out = ["Traceback (most recent call last):"]
    out.extend(f.rstrip() for f in traceback.format_list(user_frames))
    out.extend(f.rstrip() for f in traceback.format_exception_only(type(exc), exc))
    return "\n".join(out)


def _main(argv):
    if len(argv) >= 2 and argv[0] == "--run":
        path = argv[1]
        import kc as _kc  # same file, imported as the public module

        with builtins.open(path, "r", encoding="utf-8") as f:
            src = f.read()
        g = {"__name__": "__main__", "__file__": "script.py", "kc": _kc, "json": json}
        sys.argv = ["script.py"] + argv[2:]
        try:
            code = compile(src, "script.py", "exec")
            exec(code, g)
            return 0
        except SystemExit as e:
            if isinstance(e.code, int):
                return e.code
            if e.code:
                print(e.code, file=sys.stderr)
                return 1
            return 0
        except BaseException as e:
            print(_format_user_traceback(e), file=sys.stderr)
            return 1
    if not argv or argv[0] in ("-h", "--help"):
        print(__doc__)
        return 0
    verb, rest, opts = argv[0], [], {}
    i = 1
    while i < len(argv):
        if argv[i] == "--opts" and i + 1 < len(argv):
            opts.update(json.loads(argv[i + 1]))
            i += 2
            continue
        rest.append(argv[i])
        i += 1
    r = cmd(verb, *rest, **opts)
    print(r.out)
    return 0 if r.ok else 1


if __name__ == "__main__":
    sys.exit(_main(sys.argv[1:]))
