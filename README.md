# shell-over-http

Talk to a machine's shell over plain HTTP. You `POST` a line, you get the
output back — like a chat with a terminal that remembers what you did. Any
client that can reach it and knows the token can use it: an agent, a bot,
`curl`, your own tooling. No SSH involved; HTTP is the whole protocol.

Open the server's URL in a browser and you get a real terminal — a built-in
web UI (embedded in the binary) that logs in with your token and drives `/run`:

![The browser UI, styled as a real terminal](docs/chat-ui.jpg)

> **This serves a shell on purpose.** There is no allow-list and no sandbox:
> the token is the only gate, and whoever holds it gets a full shell as the
> user running the process — `shutdown`, `rm -rf`, any file that user can
> touch. The operator who starts it is responsible for who can reach the port
> and who holds the token. The server prints this plainly at startup. Treat the
> token like a password.

## The three interfaces

| Endpoint        | Shape                        | Use it for |
|-----------------|------------------------------|------------|
| **`POST /run`** | **conversational**           | **The main one. One turn in, output + exit code out; the shell keeps cwd/env/vars across turns.** |
| `POST /exec`    | stateless one-shot           | A single command with no memory. |
| `/sessions`     | raw PTY (create/input/output)| Full-screen / interactive programs: vim, top, a REPL. |
| `GET /`         | terminal web UI              | A full terminal in the browser: token login, live bash prompt, history, `clear`/`logout`. |

Most callers only need `/run`. For humans, open the server's URL in a browser —
`GET /` serves a self-contained terminal UI (no build step, embedded in the
binary) that logs in with the token and talks to `/run`. The token is entered
like a password (not echoed); the prompt tracks your cwd and turns red after a
command fails. `clear` wipes the screen, `logout` disconnects.

### `POST /run` — the conversation

```bash
TOKEN=...; U=http://127.0.0.1:8080/run
H="-H X-Token:$TOKEN"

curl -s $H -X POST $U -d '{"session":"dev1","input":"cd /etc && ls | head -3"}'
# {"session":"dev1","output":"adduser.conf\nalternatives\napt\n","exit":0}

curl -s $H -X POST $U -d '{"session":"dev1","input":"pwd"}'
# {"session":"dev1","output":"/etc\n","exit":0}        <- still in /etc
```

- `session` names the conversation; omit it and the server assigns one and
  returns it. Reuse the id to keep state; use different ids for independent
  shells.
- Response: `output` (clean — no prompt, no echoed command, no ANSI), `exit`
  (the command's real exit code), and `timeout: true` if it ran past
  `timeout_sec` (default 60).
- End a conversation with `DELETE /run/{session}`.

### `POST /exec` — one-shot
```bash
curl -s -H "X-Token: $TOKEN" -X POST http://127.0.0.1:8080/exec \
  -d '{"cmd":"whoami; uname -s", "timeout_sec":30}'
# {"exit":0,"output":"you\nLinux\n"}
```

### Raw PTY session (interactive / TUI)
```bash
ID=$(curl -s $H -X POST http://127.0.0.1:8080/sessions | jq -r .id)
curl -s $H -X POST --data-binary $'top\n' http://127.0.0.1:8080/sessions/$ID/input
curl -s $H "http://127.0.0.1:8080/sessions/$ID/output?wait=800"   # raw terminal bytes
curl -s $H -X DELETE http://127.0.0.1:8080/sessions/$ID
```

`GET /health` needs no token and returns `ok`.

## Cross-platform & native shell

Targets POSIX shells; runs the same on Linux, macOS, and WSL. The shell is
auto-detected so it behaves like the user's own terminal:

1. `-shell` flag, if given, else
2. `$SHELL` (so **zsh** on a stock macOS, **bash** on a stock Linux), else
3. the first of `bash`, `zsh`, `sh` on `PATH`.

Shell-native syntax works (zsh globbing/flags, bash arrays, etc.).

## Exposing it (tunnels)

By default it listens on loopback only. To reach it from elsewhere, publish it
through a tunnel with `-expose`; the provider terminates TLS and gives you an
HTTPS URL, which is why this program carries no TLS of its own. When exposing
and you didn't pick a port, it binds a free loopback port automatically.

```bash
./shell-over-http -expose cloudflare   # needs `cloudflared`
./shell-over-http -expose ngrok        # needs `ngrok` (authed)
./shell-over-http -expose tailscale    # needs `tailscale` with Funnel enabled
```

The public URL is printed in the startup banner. Providers live behind one
small interface (`Exposer` in `cmd/server/expose.go`) — add another by
implementing `Name` / `Expose` / `Close` and one line in `newExposer`.

## Build & run

Requires Go 1.21+. Same on Linux and macOS:

```bash
go build -o shell-over-http ./cmd/server
export SHELL_HTTP_TOKEN="$(openssl rand -hex 24)"   # required; refuses to start without it
./shell-over-http -addr 127.0.0.1:8080
```

Flags: `-addr` (default `127.0.0.1:8080`; port `0` picks a free one),
`-shell` (default: auto-detect), `-expose` (`none|cloudflare|ngrok|tailscale`).
Auth header on every request: `X-Token: <token>` or `Authorization: Bearer <token>`.

At startup it prints a banner with the local URL, any public URL, the detected
shell, a non-reversible fingerprint of the live token, and exactly what the
endpoint grants. Read it before leaving it running.

## Client library

`examples/client.py` wraps all three modes, including a `Conversation` class
over `/run`:

```python
from client import Conversation, exec
exec("uname -a")                      # one-shot
c = Conversation("dev1")
print(c.run("cd /tmp && pwd"))        # -> /tmp
print(c.run("echo $PWD"))             # -> /tmp  (remembered)
```

## Running in WSL

```bash
go build -o shell-over-http ./cmd/server
export SHELL_HTTP_TOKEN="$(openssl rand -hex 24)"
./shell-over-http                      # loopback; WSL2 forwards localhost to Windows
```
From Windows: `curl.exe -H "X-Token: <token>" -X POST http://localhost:8080/run -d "{\"input\":\"uname -a\"}"`.

## Operating it safely

The design is "pure control"; these are the operator's responsibilities:

1. **Always set a strong `SHELL_HTTP_TOKEN`.** The server refuses to start without one.
2. **Keep it on loopback unless you mean to publish it.** A tunnel gives HTTPS;
   the token is still your only access control. Rotate it if it leaks — the
   banner fingerprint lets you confirm which token is live.
3. The process runs commands **as the user that started it**. Run it as an
   unprivileged user unless you deliberately want root's power exposed.
4. Ctrl-C stops the process, which closes any tunnel and frees the port.

## Layout

```
cmd/server/main.go     service, routing, banner, port discovery
cmd/server/repl.go     /run — the conversational shell
cmd/server/expose.go   tunnel abstraction + cloudflare/ngrok/tailscale
cmd/server/ui.go       serves the embedded chat UI at /
cmd/server/web/        index.html (embedded into the binary)
examples/client.py     reference HTTP client
```

## License

MIT — see [LICENSE](LICENSE).
