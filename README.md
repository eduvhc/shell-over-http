<div align="center">

# shell-over-http

**A shell, served over HTTP.** `POST` a line, run it on the host — for agents, bots, scripts, or a browser. No SSH; HTTP is the whole protocol.

![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)
![Linux](https://img.shields.io/badge/Linux-FCC624?logo=linux&logoColor=black)
![macOS](https://img.shields.io/badge/macOS-000000?logo=apple&logoColor=white)
![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)

<table>
<tr>
<td align="center" width="50%"><img src="docs/screenshot.jpg" alt="Browser terminal"><br><sub><b><code>GET /</code></b> — browser terminal</sub></td>
<td align="center" width="50%"><img src="docs/watcher.jpg" alt="Live session watcher"><br><sub><b><code>GET /live</code></b> — watch any session live (read-only)</sub></td>
</tr>
</table>

</div>

```bash
curl -fsSL https://raw.githubusercontent.com/eduvhc/shell-over-http/main/install.sh | sh
```

## Introduction

shell-over-http serves a real shell over plain HTTP. Any client that reaches it
with a shared token can run commands on the host — an agent, a `curl` one-liner,
your own tooling, or a human in a browser. The main endpoint, `POST /run`,
behaves like a conversation: send a command, get its output and exit code, and
the shell keeps your `cd`, variables, and environment between calls.

## Features

- **`POST /run`** — conversational shell; state persists per session.
- **`POST /exec`** — stateless one-shot command.
- **`/sessions`** — raw PTY for interactive / TUI programs (vim, top, a REPL).
- **`GET /`** — a browser terminal: token login, syntax highlighting, 8 themes.
- **`GET /live`** — a read-only watcher: stream any session live (great for agents).
- **`shell-over-http update`** — self-update to the latest release (checksum-verified, atomic).
- Single static binary — no runtime, no CDN; the web UIs are baked in.
- Cross-platform (Linux / macOS / WSL); auto-detects your shell.
- Optional one-flag tunnel via Cloudflare, ngrok, or Tailscale.

> [!WARNING]
> **This serves a shell on purpose.** There is no allow-list and no sandbox: the
> token is the only gate, and whoever holds it gets a full shell as the user
> running the process — `shutdown`, `rm -rf`, any file that user can touch. You
> are responsible for who can reach the port and who holds the token. Treat it
> like a password.

## Quickstart

Install the binary for your machine (Linux / macOS / WSL):

```bash
curl -fsSL https://raw.githubusercontent.com/eduvhc/shell-over-http/main/install.sh | sh
```

The installer detects your OS and architecture, downloads the matching release,
verifies its SHA-256 checksum, and puts `shell-over-http` on your PATH.

Run it with **no arguments** — it generates a token and picks a free port, and
prints both in the banner:

```bash
shell-over-http
```

Open the printed URL in a browser and log in with the token, or send the token
on every request (`X-Token: <token>` or `Authorization: Bearer <token>`) to the
endpoints above.

| Flag / env | Default | |
|---|---|---|
| `SHELL_HTTP_TOKEN` | generated | The shared secret. Set it to pin a known token. |
| `-addr` | `127.0.0.1:0` | Listen address; port `0` picks a free one. |
| `-shell` | auto | Shell to run; else `$SHELL`, then `bash` / `zsh` / `sh`. |
| `-expose` | `none` | Publish via a tunnel: `cloudflare`, `ngrok`, `tailscale`. |
| `-version` | | Print the version and exit. |

Update to the latest release in place — it verifies the download's checksum and
swaps the binary atomically, so a bad download never breaks your install:

```bash
shell-over-http update          # or: update --check to only look
```

Full reference — every flag, the endpoints, exposing, and security — is in
**[docs/USAGE.md](docs/USAGE.md)**.

## Contributing

Built in Go (**1.27+**), one dependency (`creack/pty`). Build and run it:

```bash
git clone https://github.com/eduvhc/shell-over-http
cd shell-over-http
go build -o shell-over-http ./cmd/server
```

```
cmd/server/main.go    service, routing, banner, token + port discovery
cmd/server/repl.go    /run — the conversational shell
cmd/server/expose.go  tunnel abstraction (add a provider: implement Exposer)
cmd/server/ui.go      serves the embedded browser UIs (/ and /live)
cmd/server/web/       index.html, live.html + vendored xterm.js (go:embed)
```

Release binaries are built by [`scripts/build-release.sh`](scripts/build-release.sh)
and published by [`.github/workflows/release.yml`](.github/workflows/release.yml)
on every `v*` tag. Issues and pull requests welcome.

## License

[MIT](LICENSE).
