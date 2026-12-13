# webterm

A terminal in your browser, served by a single Go binary.

`webterm serve` runs your shell (or any command) on a pseudo-terminal and
attaches browsers to it over WebSocket, rendered by [xterm.js](https://xtermjs.org) 6.
The browser client is embedded in the binary: no Node toolchain to build it,
no CDN at run time.

```console
$ webterm serve
time=… level=INFO msg="serving terminal" addr=127.0.0.1:7681 command=[/bin/zsh]
http://127.0.0.1:7681/?token=6319cb3e…
```

Open the printed URL.

## Features

- **Sessions outlive connections.** Reload the page or lose the network and
  you are reattached to the same shell, with the output you missed replayed.
  Each tab is its own session; sessions nobody returns to are reaped.
- **Any command.** `webterm serve -- tmux new -A -s main`, `-- htop`, `-- claude`.
- **A full terminal.** True colour, mouse reporting, wide characters,
  clickable links, GPU rendering with a DOM fallback, light and dark themes.
- **Locked down by default.** Loopback only, token required, cross-origin
  WebSocket upgrades rejected. See [Security](#security).

## Install

Requires Go 1.27+ and macOS or Linux.

```sh
make build          # produces bin/webterm
# or
go install github.com/dimetron/web-term/cmd/webterm@latest
```

## Usage

```
webterm serve [flags] [-- command [args...]]

  -a, --addr string            address to listen on (default "127.0.0.1:7681")
  -C, --dir string             working directory for new sessions
      --open                   open the terminal in the default browser
      --session-ttl duration   how long a session survives unattached (default 10m; 0 ends it on disconnect)
      --max-sessions int       maximum concurrent sessions (default 16)
      --replay-bytes int       output kept per session for replay (default 1 MiB)
      --allow-remote           permit listening on a non-loopback address
      --tls-cert, --tls-key    serve HTTPS
      --log-level, --log-format
```

The URL is the only thing written to stdout, so it can be captured:
`url=$(webterm serve --addr 127.0.0.1:0 | head -1)`. Logs go to stderr.

Set `WEBTERM_TOKEN` to choose the access token yourself, for example to keep
one URL valid across restarts.

## Security

A web terminal is remote code execution by design: whoever reaches it runs
commands as you. webterm's defaults assume that.

- **Loopback only.** Any other bind address is refused without `--allow-remote`.
- **Access token.** A random 256-bit token is minted per run and required by
  every route except `/healthz`. The first request trades it for an
  `HttpOnly`, `SameSite=Strict` cookie and redirects to `/`, so the token
  leaves the address bar and page scripts can never read it.
- **Same-origin WebSocket.** An upgrade whose `Origin` differs from the host
  is rejected, so another site cannot drive your shell from your browser.
- **Confined page.** A Content-Security-Policy restricts scripts and
  connections to the server itself, and framing is denied.
- **No content logging.** Only lifecycle events are logged, never what is
  typed or printed.

To reach it from another machine, prefer an SSH tunnel
(`ssh -L 7681:127.0.0.1:7681 host`) or a private network such as Tailscale
over `--allow-remote`. If you do bind publicly, use `--tls-cert`/`--tls-key`:
without TLS the token crosses the network in clear text.

## Layout

```
cmd/webterm/          main: signal handling, exit code
internal/cli/         cobra commands and flag validation
internal/server/      HTTP routes, auth, WebSocket protocol
internal/session/     sessions that outlive connections; replay buffer; registry
internal/ptyshell/    the one package that spawns processes (PTY)
internal/webui/       embedded browser client
  static/app.js         hand-written ES module, no build step
  static/vendor/xterm/  xterm.js as published, pinned by scripts/vendor-xterm.sh
docs/                 design notes
```

Dependencies point one way: `cli → server → session`, with `ptyshell`
injected into the session registry by `cli`. `server` and `session` never
import `os/exec`, which is what lets their tests run against a scripted fake
shell (`internal/session/sessiontest`).

### Wire protocol

One WebSocket (`/ws?session=<id>`) per attached terminal.

- **Binary frames** carry terminal bytes verbatim, both ways.
- **Text frames** carry JSON control messages:

| Direction | Message |
|---|---|
| client → server | `{"type":"resize","cols":120,"rows":40}` |
| server → client | `{"type":"session","id":"…","resumed":true}` (always first) |
| server → client | `{"type":"exit","code":0}` |
| server → client | `{"type":"error","message":"…"}` |

Close code `4001` means another connection took the session over.

## Development

```sh
make check        # golangci-lint + go test -race
make run          # go run ./cmd/webterm serve
make vendor-web   # re-fetch the pinned xterm.js files
make help
```

The tests include an end-to-end case that runs the real CLI against a real
PTY and drives it with a WebSocket client.

## Why xterm.js

The alternatives considered (ghostty-web, restty, wterm) and the reasoning
are in [docs/terminal-frontends-2026.md](docs/terminal-frontends-2026.md).
In short: xterm.js 6 is the most complete and most widely deployed, and
ghostty-web, which the projects this one is modelled on use, has mouse
reporting only in prereleases.

## Limitations

- Unix only (macOS, Linux); there is no Windows ConPTY backend.
- One browser per session: a second attach takes the session over instead of
  mirroring it.
- No output flow control: a program that prints faster than the browser can
  render will grow the tab's memory until it stops.
- Replay is the last `--replay-bytes` of raw output, so after a long absence
  the top of the replayed scrollback can start mid-line. Terminal modes set by
  output that has since been trimmed (mouse reporting, alternate screen,
  bracketed paste) are tracked and restored ahead of the replay.
