# Usage & launch options

Complete reference for launching and driving `shell-over-http`.

```
shell-over-http [flags]
```

Run with no flags and it generates a token, binds a free loopback port, and
prints a banner with the URL, the token, the detected shell, and exactly what it
grants. Every launch option below is optional.

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-addr <host:port>` | `127.0.0.1:0` | Listen address. Port `0` picks a free port. If a fixed port is already taken, it falls back to a free one. Bind `0.0.0.0` to accept non-loopback connections (see [Security](#security)). |
| `-shell <path>` | auto-detect | Shell to run. Overrides detection. |
| `-expose <provider>` | `none` | Publish through a tunnel: `none`, `cloudflare`, `ngrok`, or `tailscale`. See [Exposing](#exposing). |
| `-idle-timeout <dur>` | `30m` | Close a session (a `/run` conversation or a `/sessions` PTY) after this long with no activity. Accepts Go durations, e.g. `45m`, `2h`. |
| `-max-sessions <n>` | `8` | Max concurrent sessions, enforced separately for `/run` and `/sessions`. Over the cap, creation returns `429`. |
| `-session-dir <path>` | `$TMPDIR/shell-over-http-sessions` | Directory for per-session output logs (see [Session output logs](#session-output-logs)). |
| `-version` | — | Print the version and exit. |
| `-h`, `-help` | — | Print flag usage and exit. |

## Environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SHELL_HTTP_TOKEN` | generated | The shared secret required on every request. If unset, a random token is generated for the run and printed in full in the banner. Set it to pin a known value; then only its SHA-256 fingerprint is shown. |
| `SHELL` | — | Consulted by shell auto-detection (see below). |

## Token

- **Unset** → a fresh random token (24 bytes, hex) is generated per run and shown
  in full in the banner. It changes every restart.
- **Set `SHELL_HTTP_TOKEN`** → that value is used and the banner shows only a
  short non-reversible fingerprint, so logs never carry the secret.

Send the token on **every** request (except `GET /health`). Four forms are
accepted, in this order of preference:

```
/t/<token>/run            # path prefix (preferred)
X-Token: <token>          # header
Authorization: Bearer <token>
?token=<token>            # query parameter
```

The path-prefix form works on any route: `/t/<token>/sessions/{id}/output`,
`/t/<token>/exec`, and so on. The server strips `/t/<token>` before routing and
logging, so the token never reaches request logs.

> The URL forms (`/t/<token>/…` and `?token=`) exist for clients that cannot set
> headers. A token in a URL can still be recorded by intermediaries (proxies,
> browser history). Prefer the header forms where you can.

## GET form for every POST route

Every `POST` route also answers `GET`, taking the request body as a
**base64-encoded JSON string** in the `p` query parameter:

| POST | Equivalent GET |
|------|----------------|
| `POST /run` | `GET /run?p=<base64>` |
| `POST /exec` | `GET /exec?p=<base64>` |
| `POST /sessions` | `GET /sessions?p=<base64>` (body ignored; `p` optional) |
| `POST /sessions/{id}/input` | `GET /sessions/{id}/input?p=<base64>` (`p` encodes the raw bytes) |

Decoding is lenient: **either alphabet** (URL-safe `-_` or standard `+/`), **with
or without `=` padding**, is accepted — so plain `base64` output works as-is. A
literal `+` in a URL query is received as a space, which the server converts back,
so even un-escaped standard base64 decodes correctly. Same status codes and
response bodies as the POST form; input that isn't valid base64 returns `400`.

```bash
# Plain base64 is fine — no URL-safe conversion needed.
P=$(printf '%s' '{"input":"uname -a"}' | base64 -w0)
curl -s -G "http://127.0.0.1:8080/t/<token>/run" --data-urlencode "p=$P"
```

## Shell auto-detection

With no `-shell`, the shell is chosen to match the host:

1. `-shell <path>`, if given, else
2. `$SHELL` — typically **zsh** on macOS, **bash** on Linux — if it exists, else
3. the first of `bash`, `zsh`, `sh` found on `PATH`, else
4. `/bin/sh`.

Shell-native syntax works accordingly (bash arrays, zsh glob flags, and so on).

## Port selection

- `-addr 127.0.0.1:0` (default) → the OS assigns a free port.
- `-addr 127.0.0.1:8080` → binds that port; if it is busy, falls back to a free
  one rather than failing.
- The actual bound address is printed in the banner and handed to any tunnel.

## Exposing

By default the server listens on loopback only. `-expose` publishes it through a
tunnel that terminates TLS and gives you an HTTPS URL (which is why the program
ships no TLS of its own). The public URL appears in the banner.

| Provider | Flag | Requires |
|----------|------|----------|
| Cloudflare | `-expose cloudflare` | [`cloudflared`](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/) on `PATH` |
| ngrok | `-expose ngrok` | [`ngrok`](https://ngrok.com/download) on `PATH`, authenticated |
| Tailscale | `-expose tailscale` | [`tailscale`](https://tailscale.com/download) with Funnel enabled |

The token remains your only access control even when exposed. Rotate it if it
leaks — the banner fingerprint confirms which token is live.

## Launch examples

```bash
# Zero config: generated token, random free port, loopback only.
shell-over-http

# Pin a known token and a fixed port (handy for scripts).
SHELL_HTTP_TOKEN="$(openssl rand -hex 24)" shell-over-http -addr 127.0.0.1:8080

# Force a specific shell.
shell-over-http -shell /bin/bash

# Publish over a Cloudflare tunnel (grabs a free loopback port automatically).
shell-over-http -expose cloudflare

# Accept connections from other hosts on the LAN (no tunnel). Loopback-only is
# the safe default; do this only when you mean to.
SHELL_HTTP_TOKEN=... shell-over-http -addr 0.0.0.0:8080
```

## Endpoints

All take the token header except `GET /health`.

### `POST /run` — conversational

One turn in, output + exit code out; state persists per `session`.

Request body:

| Field | Type | Default | |
|-------|------|---------|---|
| `input` | string | — | **Required.** The command line to run. |
| `session` | string | assigned | Conversation id. Omit it and the server assigns one and returns it; reuse it to keep `cd`, variables, and environment. |
| `timeout_sec` | int | `60` | Per-command timeout. |

Response: `{ "session", "output", "exit", "timeout"?, "error"? }`.

End a conversation with `DELETE /run/{session}`.

```bash
TOKEN=...; U=http://127.0.0.1:8080
curl -s -H "X-Token:$TOKEN" -X POST $U/run \
  -d '{"session":"dev1","input":"cd /etc && ls | head -3"}'
curl -s -H "X-Token:$TOKEN" -X POST $U/run \
  -d '{"session":"dev1","input":"pwd"}'   # still in /etc
```

### `POST /exec` — one-shot

Stateless. Request `{ "cmd", "timeout_sec"? }`; response `{ "exit", "output", "error"? }`.

```bash
curl -s -H "X-Token:$TOKEN" -X POST $U/exec \
  -d '{"cmd":"whoami; uname -s","timeout_sec":30}'
```

### `/sessions` — raw PTY

For interactive / full-screen programs (vim, top, a REPL).

```bash
ID=$(curl -s -H "X-Token:$TOKEN" -X POST $U/sessions | jq -r .id)
curl -s -H "X-Token:$TOKEN" -X POST --data-binary $'top\n' $U/sessions/$ID/input
curl -s -H "X-Token:$TOKEN" "$U/sessions/$ID/output?wait=800"   # raw bytes
curl -s -H "X-Token:$TOKEN" -X DELETE $U/sessions/$ID
```

- `GET /sessions/{id}/output?wait=<ms>` long-polls for new bytes. `wait` is
  capped at **15000 ms**; larger values are clamped, not rejected. This **drains**
  the buffer: each byte is returned once, to whoever reads first.
- The in-memory output buffer holds up to **512 KB** per session; older bytes are
  dropped from the front once exceeded. The full stream is still on disk.
- `GET /sessions?list=1` lists live sessions (does not create one):
  `[{"id","closed","bytes","idle_sec"}, ...]`.
- `GET /sessions/{id}/log?offset=<n>&wait=<ms>` tails the on-disk log from byte
  `offset`. Unlike `/output` it does **not** drain the live buffer, so any number
  of readers can watch without stealing bytes from the driver. Responds with the
  raw bytes `[offset, end)` and two headers: `X-Next-Offset` (pass as the next
  `offset`) and `X-Closed` (`true` once the shell has exited). `wait` long-polls
  for growth, capped at **15000 ms**. This powers the watcher at `GET /live`.

### Session output logs

Each PTY session appends its raw output to a per-session file under
`-session-dir` (default `$TMPDIR/shell-over-http-sessions`) as bytes arrive. The
files are **kept after the session ends**. Sessions are also reaped after
`-idle-timeout` of inactivity, and creation is refused with `429` once
`-max-sessions` live sessions exist.

### `GET /` — browser terminal

A self-contained terminal UI (embedded in the binary): token login, a live
prompt that tracks your cwd, shell syntax highlighting, command history,
`clear` / `logout`, and eight themes (`theme <name>`, or the title-bar picker).

### `GET /live` — read-only session watcher

A self-contained page (embedded in the binary, xterm.js bundled — no CDN) that
lists the live sessions and streams a chosen one's output **read-only**: it tails
`/sessions/{id}/log`, so watching never steals bytes from whatever is driving the
session. Good for observing an agent or a long-running job. Token login as on
`GET /`, or open `GET /live?token=<token>` to auto-attach.

### `GET /health` — liveness

Returns `ok`. No token required.

## Updating

```
shell-over-http update          # update to the latest release, in place
shell-over-http update --check  # report whether a newer release exists, change nothing
```

`update` resolves the latest GitHub release, downloads the asset for your OS and
architecture, and **verifies its SHA-256 against the release's `SHA256SUMS` before
replacing anything**. The new binary is written to a temp file beside the current
one and swapped in with an atomic rename, so a failed, partial, or tampered
download never overwrites a working install (fail-safe). It needs write permission
to the directory the binary lives in (use `sudo` for `/usr/local/bin`). Restart
the server afterwards to run the new version.

On startup the server also does a best-effort check and prints a one-line notice
to stderr if a newer release is available. Disable it with
`SHELL_HTTP_NO_UPDATE_CHECK=1`; it never blocks or delays startup.

## Security

"Pure control" is the design — these are operator responsibilities, not
guardrails the program imposes:

1. **Mind the token.** Unset → generated and printed per run; set
   `SHELL_HTTP_TOKEN` to pin a value you control. It is the only gate.
2. **Stay on loopback unless you mean to publish it.** `-addr 0.0.0.0:...` or a
   tunnel exposes the shell to others; the token is still the only access
   control.
3. **Mind the user.** Commands run as whoever started the process. Run it
   unprivileged unless you deliberately want root's reach exposed.
4. **Ctrl-C** stops the process, closing any tunnel and freeing the port.
