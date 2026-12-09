#!/usr/bin/env python3
"""
Client for shell-over-http. Three ways to talk to the server:

  exec(cmd)          one command, no memory (POST /exec)
  Conversation       a persistent chat with the shell (POST /run)   <- the main one
  Session            a raw PTY, for interactive/TUI programs (/sessions)

Usage:
    export SHELL_HTTP_TOKEN=... ; export SHELL_HTTP_URL=http://127.0.0.1:8080
    python3 client.py
"""
import json
import os
import urllib.request

BASE = os.environ.get("SHELL_HTTP_URL", "http://127.0.0.1:8080")
TOKEN = os.environ["SHELL_HTTP_TOKEN"]
HDR = {"X-Token": TOKEN}


def _req(method, path, data=None, raw=False):
    body = data if raw else (json.dumps(data).encode() if data is not None else None)
    r = urllib.request.Request(BASE + path, data=body, method=method, headers=HDR)
    with urllib.request.urlopen(r) as resp:
        return resp.read()


def exec(cmd, timeout_sec=60):
    """Run one command with no memory. Returns (exit_code, output)."""
    j = json.loads(_req("POST", "/exec", {"cmd": cmd, "timeout_sec": timeout_sec}))
    return j["exit"], j["output"]


class Conversation:
    """A persistent chat with the shell: cwd, env and variables survive calls.

    Each run() is one turn — send a line, get its output and exit code back.
    """

    def __init__(self, session=None):
        self.session = session

    def run(self, line, timeout_sec=60):
        req = {"input": line, "timeout_sec": timeout_sec}
        if self.session:
            req["session"] = self.session
        j = json.loads(_req("POST", "/run", req))
        self.session = j["session"]  # remember the assigned id
        self.exit = j["exit"]
        if j.get("timeout"):
            return j["output"] + "\n(timed out)"
        return j["output"]

    def close(self):
        if self.session:
            _req("DELETE", f"/run/{self.session}")


class Session:
    """A raw PTY. For interactive/TUI programs; output is raw terminal bytes."""

    def __init__(self):
        self.id = json.loads(_req("POST", "/sessions"))["id"]

    def send(self, text):
        _req("POST", f"/sessions/{self.id}/input", data=text.encode(), raw=True)

    def read(self, wait_ms=500):
        j = json.loads(_req("GET", f"/sessions/{self.id}/output?wait={wait_ms}"))
        return j["data"], j["closed"]

    def close(self):
        _req("DELETE", f"/sessions/{self.id}")


if __name__ == "__main__":
    print("# one-shot")
    code, out = exec("echo hello from $(hostname); date")
    print(f"exit={code}\n{out}")

    print("# conversation (state persists between turns)")
    c = Conversation("demo")
    print("turn 1:", c.run("cd /tmp && pwd").strip())
    print("turn 2:", c.run("export WHO=ada; echo $WHO still here in $PWD").strip())
    c.run("ls /nope")
    print("turn 3 exit code:", c.exit)
    c.close()
