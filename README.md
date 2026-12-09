<div align="center">

# shell-over-http

**A shell, served over HTTP.** `POST` a line, get the output back — for agents, bots, scripts, or a browser. No SSH; HTTP is the whole protocol.

![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)
![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)
![Platform: Linux · macOS · WSL](https://img.shields.io/badge/platform-Linux%20%C2%B7%20macOS%20%C2%B7%20WSL-555)

![shell-over-http, a browser terminal styled like Ubuntu's](docs/screenshot.jpg)

</div>

Point any HTTP client at it with a token and you can run commands on the host:
an agent, a `curl` one-liner, your own tooling — or a human, by opening the URL
in a browser and getting the terminal above. One endpoint (`/run`) behaves like
a conversation: you send a command, you get its output and exit code, and the
shell remembers your `cd`, your variables, your environment between calls.

> [!WARNING]
> **This serves a shell on purpose.** There is no allow-list and no sandbox:
> the token is the only gate, and whoever holds it gets a full shell as the user
> running the process — `shutdown`, `rm -rf`, any file that user can touch. The
> operator who starts it is responsible for who can reach the port and who holds
> the token. Treat the token like a password. See [Security](#security).

## Quickstart

Grab a prebuilt binary from the [releases](../../releases) page, or build it:

```bash
git clone <repo> && cd shell-over-http
go build -o shell-over-http ./cmd/server
```

Run it with **no arguments** — it generates a token and picks a free port, then
prints both in the banner:

```bash
./shell-over-http
# ============================================================
#   shell-over-http v1.0.0  --  a shell, served over HTTP
# ============================================================
#   Local   : http://127.0.0.1:43219
#   Token   : 9f3c...   <- generated for this run
#   ...
```

Open that URL in a browser and log in with the token, or drive it from the
command line (copy the URL and token from the banner):

```bash
curl -s -H "X-Token: <token>" \
  -X POST http://127.0.0.1:43219/run \
  -d '{"input":"echo hello from $(hostname)"}'
# {"session":"r1","output":"hello from your-box\n","exit":0}
```

To pin them yourself — handy for scripts — set the token and a fixed port:

```bash
export SHELL_HTTP_TOKEN="$(openssl rand -hex 24)"
./shell-over-http -addr 127.0.0.1:8080
```

> The examples below use `127.0.0.1:8080`; with the defaults, use the port from
> the banner instead.

## Features

- **Conversational** — `/run` keeps a real shell per session; `cd`, exports and
  variables persist across requests. Output comes back clean: no prompt, no
  echoed command, no ANSI noise, plus the real exit code.
- **A terminal in the browser** — `GET /` serves a self-contained UI (embedded
  in the binary) styled as a real terminal: token login, a live bash prompt that
  tracks your cwd, shell **syntax highlighting**, command history,
  `clear` / `logout`, fullscreen by default, and **eight switchable themes**.
- **Cross-platform** — one static binary on Linux, macOS, and WSL. Auto-detects
  your shell, so zsh behaves like zsh and bash like bash.
- **Exposable** — publish it through Cloudflare, ngrok, or Tailscale with one
  flag; the tunnel provides HTTPS. Providers sit behind a one-method interface.
- **Runs with zero config** — no token? it generates one. No port? it picks a
  free one. Both are printed in the banner, which also spells out exactly what
  the server grants, so you run it knowingly. Binds to loopback by default.
- **Small** — a few hundred lines of Go, one dependency (`creack/pty`).

## Themes

The browser terminal fills the viewport and ships with eight themes. Pick one
from the title bar, or type `theme <name>` once connected — your choice is
remembered in the browser. Syntax highlighting adapts to whichever theme is
active.

| Dracula | Matrix |
|:---:|:---:|
| ![Dracula theme](docs/theme-dracula.jpg) | ![Matrix theme](docs/theme-matrix.jpg) |
| **Light** | **Ubuntu** (default) |
| ![Light theme](docs/theme-light.jpg) | ![Ubuntu theme](docs/screenshot.jpg) |

Also included: `dark`, `solarized`, `nord`, `amber`.

## The interfaces

| Endpoint        | Shape            | Use it for |
|-----------------|------------------|------------|
| **`POST /run`** | conversational   | **The main one.** One turn in, output + exit code out; state persists across turns. |
| `POST /exec`    | stateless one-shot | A single command with no memory. |
| `/sessions`     | raw PTY          | Full-screen / interactive programs: vim, top, a REPL. |
| `GET /`         | terminal web UI  | A real terminal in the browser over `/run`. |
| `GET /health`   | liveness         | Returns `ok`, no token needed. |

### `POST /run` — the conversation

```bash
TOKEN=...; U=http://127.0.0.1:8080/run; H="-H X-Token:$TOKEN"

curl -s $H -X POST $U -d '{"session":"dev1","input":"cd /etc && ls | head -3"}'
# {"session":"dev1","output":"adduser.conf\nalternatives\napt\n","exit":0}

curl -s $H -X POST $U -d '{"session":"dev1","input":"pwd"}'
# {"session":"dev1","output":"/etc\n","exit":0}        <- still in /etc
```

- `session` names the conversation. Omit it and the server assigns one and
  returns it; reuse the id to keep state, or use different ids for independent
  shells.
- The response carries `output`, `exit` (the command's real code), and
  `timeout: true` if it ran past `timeout_sec` (default 60).
- End a conversation with `DELETE /run/{session}`.

### `POST /exec` — one-shot

```bash
curl -s $H -X POST http://127.0.0.1:8080/exec \
  -d '{"cmd":"whoami; uname -s", "timeout_sec":30}'
# {"exit":0,"output":"you\nLinux\n"}
```

### Raw PTY session — interactive / TUI

```bash
ID=$(curl -s $H -X POST http://127.0.0.1:8080/sessions | jq -r .id)
curl -s $H -X POST --data-binary $'top\n' http://127.0.0.1:8080/sessions/$ID/input
curl -s $H "http://127.0.0.1:8080/sessions/$ID/output?wait=800"   # raw terminal bytes
curl -s $H -X DELETE http://127.0.0.1:8080/sessions/$ID
```

## Configuration

Set the token in the environment; everything else is a flag.

| | |
|---|---|
| `SHELL_HTTP_TOKEN` | The shared secret. **Optional** — if unset, the server generates one and prints it in the banner. Set it to pin a known token. |
| `-addr` | Listen address. Default `127.0.0.1:0`, where port `0` picks a free one. Pass e.g. `127.0.0.1:8080` to pin a port. |
| `-shell` | Shell to run. Default: auto-detect (see below). |
| `-expose` | Publish via a tunnel: `none` (default), `cloudflare`, `ngrok`, `tailscale`. |
| `-version` | Print the version and exit. |

Send the token on every request as `X-Token: <token>` or
`Authorization: Bearer <token>`.

At startup the server prints a banner with the local URL, any public URL, the
detected shell, the token (shown in full when generated, or as a non-reversible
fingerprint when you supplied it), and exactly what the endpoint grants. Read it
before you walk away.

### Native shell, everywhere

The shell is auto-detected so it matches the host:

1. `-shell`, if given, else
2. `$SHELL` — **zsh** on a stock macOS, **bash** on a stock Linux — else
3. the first of `bash`, `zsh`, `sh` on `PATH`.

Shell-native syntax works either way (zsh glob flags, bash arrays, and so on).

## Exposing it

It listens on loopback by default. To reach it from elsewhere, publish it
through a tunnel — the provider terminates TLS and hands you an HTTPS URL, which
is why the program carries no TLS of its own. When exposing without a chosen
port, it grabs a free loopback port automatically.

```bash
./shell-over-http -expose cloudflare   # needs `cloudflared`
./shell-over-http -expose ngrok        # needs `ngrok` (authed)
./shell-over-http -expose tailscale    # needs `tailscale` with Funnel enabled
```

The public URL appears in the startup banner. Adding a provider is one type that
implements `Exposer` (`Name` / `Expose` / `Close`) plus one line in
`newExposer` — see [`cmd/server/expose.go`](cmd/server/expose.go).

## Client library

[`examples/client.py`](examples/client.py) wraps every mode, including a
`Conversation` over `/run`:

```python
from client import Conversation, exec

exec("uname -a")                      # one-shot
c = Conversation("dev1")
print(c.run("cd /tmp && pwd"))        # -> /tmp
print(c.run("echo $PWD"))             # -> /tmp   (remembered)
c.close()
```

## How it works

- **`/run` is a real shell behind a PTY.** Each session keeps one shell process
  attached to a pseudo-terminal, so output is never block-buffered out of sight.
  Echo is turned off and the prompt suppressed, and each command is bracketed
  with a random marker printed alongside `$?` — that's how the server knows a
  command finished and what it exited with, while handing back clean output.
- **Tunnels are pluggable.** `-expose` drives a provider's CLI, extracts the URL
  it prints (or derives it, for Tailscale), and keeps it alive for the process.
- **Loopback and free ports.** It binds `127.0.0.1` by default; a busy or `0`
  port falls back to a free one so the service always comes up somewhere
  reachable, which is then printed and fed to any tunnel.

## Running in WSL

```bash
go build -o shell-over-http ./cmd/server
export SHELL_HTTP_TOKEN="$(openssl rand -hex 24)"
./shell-over-http                      # loopback; WSL2 forwards localhost to Windows
```

From Windows:

```powershell
curl.exe -H "X-Token: <token>" -X POST http://localhost:8080/run -d "{\"input\":\"uname -a\"}"
```

## Security

The design is "pure control" — these are the operator's responsibilities, not
guardrails the program imposes:

1. **Mind the token.** With none set, the server generates a strong one per run
   and prints it. Set `SHELL_HTTP_TOKEN` to pin a known value you control.
2. **Stay on loopback unless you mean to publish it.** A tunnel gives HTTPS, but
   the token is still your only access control. Rotate it if it leaks — the
   banner fingerprint confirms which token is live.
3. **Mind the user.** Commands run as whoever started the process. Run it
   unprivileged unless you deliberately want root's reach exposed.
4. **Ctrl-C** stops the process, which closes any tunnel and frees the port.

## Project layout

```
cmd/server/main.go      service, routing, banner, token + port discovery
cmd/server/repl.go      /run — the conversational shell
cmd/server/expose.go    tunnel abstraction + cloudflare / ngrok / tailscale
cmd/server/ui.go        serves the embedded terminal UI at /
cmd/server/web/         index.html (embedded into the binary)
examples/client.py      reference HTTP client
scripts/build-release.sh  cross-compile release binaries into dist/
.github/workflows/      CI release: build + publish on a v* tag
```

## Releases

Prebuilt binaries for Linux, macOS, and Windows (amd64 + arm64) are attached to
each [GitHub release](../../releases). Pushing a `v*` tag triggers
[`.github/workflows/release.yml`](.github/workflows/release.yml), which builds
them and publishes the release. To build them locally:

```bash
scripts/build-release.sh v1.0.0   # writes dist/ + SHA256SUMS
./shell-over-http -version
```

## License

[MIT](LICENSE).
