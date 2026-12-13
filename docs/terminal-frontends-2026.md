# Choosing the browser terminal (December 2026)

webterm needs a terminal emulator that runs in the browser. This is the
survey behind the choice of **xterm.js 6**, and what would change it.

## Candidates

Figures are from npm and GitHub on 2026-12-13.

| Library | Latest stable | Renderer | VT core | Stars | Notes |
|---|---|---|---|---|---|
| [xterm.js](https://github.com/xtermjs/xterm.js) | 6.0.0 | WebGL addon, DOM fallback | TypeScript | 21.4k | The terminal in VS Code. Complete mouse, IME, accessibility and addon story. |
| [ghostty-web](https://github.com/coder/ghostty-web) | 0.4.0 | Canvas 2D | Ghostty's parser, WASM | 3.1k | xterm.js-compatible API. One 680 KB file with the WASM inlined. |
| [restty](https://github.com/wiedymi/restty) | 0.3.2 | WebGPU, WebGL2 fallback | libghostty-vt, WASM | 0.4k | Own text shaping. 9.4 MB unpacked. Very active, very young. |
| [wterm](https://github.com/vercel-labs/wterm) | 0.6.1 | DOM | Zig, WASM | 3.7k | Native selection, find-in-page and screen readers, at DOM rendering speed. |

## Why xterm.js 6

- **It is complete today.** Mouse reporting, bracketed paste, IME composition,
  a screen-reader mode, OSC 8 hyperlinks and synchronized output (DEC mode
  2026, new in 6.0, which stops full-screen programs tearing mid-frame) all
  work without code on our side.
- **ghostty-web's stable release does not report the mouse.** 0.4.0 exposes
  the modes an application asks for but never sends click, drag or wheel
  reports, so vim, htop, tmux and lazygit do not respond to the pointer.
  Mouse tracking was merged upstream in January 2026
  ([#106](https://github.com/coder/ghostty-web/pull/106)), a month after
  0.4.0, and has shipped only in `0.4.0-next.N` prereleases since; there has
  been no stable release in the twelve months after it. Both reference
  projects this tool is modelled on vendor 0.4.0, and one of them carries
  about 150 lines of capture-phase event handling to work around exactly
  this. With xterm.js that code does not need to exist, and no prerelease has
  to be pinned.
- **Maturity.** xterm.js is the terminal VS Code ships, which is the widest
  real-world test any of these gets. restty and wterm were not evaluated
  hands-on; they are ruled out here on age and adoption, not on a defect.
- **No build step.** xterm.js 6 publishes self-contained ES modules, so the
  files are vendored as published and imported directly by a hand-written
  `app.js`. `go build` needs no Node toolchain.
- **Size.** About 510 KB vendored (core 345 KB, WebGL 127 KB, addons 36 KB),
  against 680 KB for ghostty-web.

## What would change the answer

- **ghostty-web** once a stable release includes mouse reporting (or if
  pinning a `next` prerelease is acceptable). Its API is
  xterm.js-compatible, so the switch is confined to the imports and option
  names in `internal/webui/static/app.js`. The draw is sharing a VT core with
  a native terminal, which matters most for unusual sequences and complex
  scripts.
- **restty** if GPU text shaping (ligatures, complex scripts) becomes a
  requirement and its size is acceptable.
- **wterm** if accessibility or native browser text selection outranks
  throughput.

## The server side

The same survey for the Go half was short:

- **PTY:** [creack/pty](https://github.com/creack/pty) 1.1.24 remains the
  standard. It is Unix-only, and so is webterm.
- **WebSocket:** [coder/websocket](https://github.com/coder/websocket) 1.8.16
  (formerly nhooyr.io/websocket) rather than gorilla/websocket. It is
  context-aware, safe for concurrent writers, rejects cross-origin upgrades by
  default, and is actively released; gorilla's last tagged release is from
  mid-2024.
- **Transport framing:** binary frames for terminal bytes. Both reference
  projects wrap output in JSON text frames, which forces them to hold back
  partial UTF-8 sequences at read boundaries and to drop legacy mouse reports
  past column 95. Binary frames remove both problems.
