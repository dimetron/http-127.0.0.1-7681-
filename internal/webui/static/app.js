// webterm browser client: an xterm.js terminal wired to the server's WebSocket.
//
// Wire protocol (see internal/server/ws.go): binary frames are raw terminal
// bytes in both directions; text frames are JSON control messages.

import { Terminal } from './vendor/xterm/xterm.mjs';
import { FitAddon } from './vendor/xterm/addon-fit.mjs';
import { WebglAddon } from './vendor/xterm/addon-webgl.mjs';
import { WebLinksAddon } from './vendor/xterm/addon-web-links.mjs';
import { Unicode11Addon } from './vendor/xterm/addon-unicode11.mjs';

const host = document.getElementById('terminal');
const statusEl = document.getElementById('status');
const sizeEl = document.getElementById('size');
const newSessionBtn = document.getElementById('new-session');

const THEMES = {
  dark: {
    background: '#16181d', foreground: '#d6dae2', cursor: '#d6dae2', cursorAccent: '#16181d',
    selectionBackground: '#3b4252',
    black: '#21252b', red: '#ff7b72', green: '#7ee787', yellow: '#e3b341',
    blue: '#79c0ff', magenta: '#d2a8ff', cyan: '#76e3ea', white: '#c9d1d9',
    brightBlack: '#6e7681', brightRed: '#ffa198', brightGreen: '#a5f3ad', brightYellow: '#f2cc60',
    brightBlue: '#a5d6ff', brightMagenta: '#e2c5ff', brightCyan: '#b3f0f4', brightWhite: '#f0f6fc',
  },
  light: {
    background: '#fbfbfc', foreground: '#24292f', cursor: '#24292f', cursorAccent: '#fbfbfc',
    selectionBackground: '#b6d5fb',
    black: '#24292f', red: '#cf222e', green: '#1a7f37', yellow: '#9a6700',
    blue: '#0969da', magenta: '#8250df', cyan: '#1b7c83', white: '#6e7781',
    brightBlack: '#57606a', brightRed: '#a40e26', brightGreen: '#2da44e', brightYellow: '#bf8700',
    brightBlue: '#218bff', brightMagenta: '#a475f9', brightCyan: '#3192aa', brightWhite: '#8c959f',
  },
};

const lightScheme = window.matchMedia('(prefers-color-scheme: light)');
const currentTheme = () => (lightScheme.matches ? THEMES.light : THEMES.dark);

const term = new Terminal({
  allowProposedApi: true, // required by the unicode addon
  cursorBlink: true,
  fontFamily: 'ui-monospace, "SF Mono", Menlo, "Cascadia Mono", "DejaVu Sans Mono", Consolas, "Symbols Nerd Font Mono", monospace',
  fontSize: 13,
  scrollback: 10000,
  macOptionIsMeta: true,
  theme: currentTheme(),
});

const fit = new FitAddon();
term.loadAddon(fit);
term.loadAddon(new WebLinksAddon());
term.loadAddon(new Unicode11Addon());
term.unicode.activeVersion = '11';
term.open(host);

// GPU rendering where available. Without it xterm.js uses its DOM renderer,
// which is slower but correct; the same fallback applies if the context is
// lost later (GPU reset, too many contexts).
try {
  const webgl = new WebglAddon();
  webgl.onContextLoss(() => webgl.dispose());
  term.loadAddon(webgl);
} catch (err) {
  console.warn('webterm: WebGL renderer unavailable, using DOM renderer', err);
}

lightScheme.addEventListener('change', () => { term.options.theme = currentTheme(); });
term.onTitleChange(title => { document.title = title ? `${title} — webterm` : 'webterm'; });

function setStatus(state, text) {
  statusEl.dataset.state = state;
  statusEl.textContent = text;
}

// ---------------------------------------------------------------------------
// Session name. sessionStorage is per tab and survives a reload, which is the
// scope wanted: a reload resumes the same shell, a second tab is a second
// terminal. The name is not a credential; the cookie authorizes the socket.
// ---------------------------------------------------------------------------
const SESSION_KEY = 'webterm.session';
const storedSession = () => { try { return sessionStorage.getItem(SESSION_KEY) || ''; } catch { return ''; } };
const rememberSession = id => { try { sessionStorage.setItem(SESSION_KEY, id); } catch { /* storage disabled */ } };
const forgetSession = () => { try { sessionStorage.removeItem(SESSION_KEY); } catch { /* storage disabled */ } };

// ---------------------------------------------------------------------------
// Connection.
// ---------------------------------------------------------------------------
const CLOSE_TAKEN_OVER = 4001;
const RECONNECT_MIN = 500;
const RECONNECT_MAX = 8000;

const encoder = new TextEncoder();
let ws = null;
let ended = false;        // the shell exited or was taken over: do not reconnect
let reconnectDelay = RECONNECT_MIN;
let reconnectTimer = null;
let lastSize = '';
// Replaying a resumed session re-runs the terminal queries in it (device
// attributes, colours, …). The program was answered the first time round;
// answering again would type the replies into whatever is running now.
let replayPending = false; // the next binary frame is the replay
let replaying = false;     // xterm.js is still parsing it

const isOpen = () => ws !== null && ws.readyState === WebSocket.OPEN;

function sendSize(force = false) {
  const size = `${term.cols}x${term.rows}`;
  sizeEl.textContent = `${term.cols}×${term.rows}`;
  if (!isOpen() || (!force && size === lastSize)) return;
  lastSize = size;
  ws.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }));
}

function connect() {
  clearTimeout(reconnectTimer);
  ended = false;
  lastSize = '';

  const url = new URL('ws', location.href);
  url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const want = storedSession();
  if (want) url.searchParams.set('session', want);

  const sock = new WebSocket(url);
  sock.binaryType = 'arraybuffer';
  ws = sock;

  sock.onopen = () => { reconnectDelay = RECONNECT_MIN; };

  sock.onmessage = ev => {
    if (sock !== ws) return;
    if (ev.data instanceof ArrayBuffer) {
      if (replayPending) {
        replayPending = false;
        replaying = true;
        term.write(new Uint8Array(ev.data), () => { replaying = false; });
        return;
      }
      term.write(new Uint8Array(ev.data));
      return;
    }
    let msg;
    try { msg = JSON.parse(ev.data); } catch { return; }
    switch (msg.type) {
      case 'session':
        // First frame. The server replays the session's buffered output next,
        // so start from a clean screen rather than stacking a second copy.
        rememberSession(msg.id);
        term.reset();
        replayPending = Boolean(msg.resumed);
        replaying = false;
        setStatus('connected', msg.resumed ? 'connected (resumed)' : 'connected');
        fit.fit();
        sendSize(true);
        term.focus();
        break;
      case 'exit':
        ended = true;
        forgetSession();
        setStatus('ended', `session ended (exit ${msg.code ?? '?'})`);
        term.write('\r\n\x1b[2m[session ended — press Enter for a new one]\x1b[0m\r\n');
        break;
      case 'error':
        setStatus('error', msg.message || 'error');
        term.write(`\r\n\x1b[31m[error: ${msg.message}]\x1b[0m\r\n`);
        break;
    }
  };

  sock.onclose = ev => {
    if (sock !== ws) return;
    ws = null;
    if (ev.code === CLOSE_TAKEN_OVER) {
      ended = true;
      forgetSession();
      setStatus('ended', 'session moved to another tab');
      term.write('\r\n\x1b[2m[session attached elsewhere — press Enter for a new one]\x1b[0m\r\n');
      return;
    }
    if (ended) return;
    scheduleReconnect();
  };
}

// A dropped link is not an ended shell: it keeps running server-side, so retry
// with backoff and resume. If the server was restarted its token changed, and
// retrying can never succeed; an authenticated probe tells the two apart.
function scheduleReconnect() {
  setStatus('reconnecting', 'disconnected — reconnecting…');
  reconnectTimer = setTimeout(async () => {
    try {
      const res = await fetch('healthz', { cache: 'no-store' });
      if (res.ok) {
        const auth = await fetch('favicon.svg', { cache: 'no-store' });
        if (auth.status === 401) {
          ended = true;
          setStatus('error', 'unauthorized — open the new URL printed by webterm');
          return;
        }
      }
    } catch { /* server unreachable: keep retrying */ }
    connect();
  }, reconnectDelay);
  reconnectDelay = Math.min(reconnectDelay * 2, RECONNECT_MAX);
}

function newSession() {
  forgetSession();
  const old = ws;
  ws = null;
  if (old) old.close(1000, 'new session');
  term.reset();
  connect();
}

// ---------------------------------------------------------------------------
// Input.
// ---------------------------------------------------------------------------
term.onData(data => {
  if (replaying) return;
  if (isOpen()) { ws.send(encoder.encode(data)); return; }
  if (ended && data === '\r') newSession();
});

// onBinary carries bytes that are not valid UTF-8 text, e.g. legacy X10 mouse
// reports past column 95. Each char code is one byte.
term.onBinary(data => {
  if (!replaying && isOpen()) ws.send(Uint8Array.from(data, c => c.charCodeAt(0)));
});

newSessionBtn.addEventListener('click', () => { newSession(); term.focus(); });

// ---------------------------------------------------------------------------
// Sizing. Debounced: each fit reflows the buffer and signals SIGWINCH, so
// fitting on every frame of a window drag makes full-screen programs tear.
// ---------------------------------------------------------------------------
let fitTimer = null;
function scheduleFit() {
  clearTimeout(fitTimer);
  fitTimer = setTimeout(() => {
    // A hidden tab measures 0×0; fitting then would collapse the terminal.
    if (document.hidden || host.clientWidth === 0 || host.clientHeight === 0) return;
    fit.fit();
  }, 80);
}

term.onResize(() => sendSize());
new ResizeObserver(scheduleFit).observe(host);
document.addEventListener('visibilitychange', () => { if (!document.hidden) scheduleFit(); });
// Web fonts and late font loads change the cell size after first paint.
document.fonts?.ready.then(scheduleFit);

fit.fit();
connect();
