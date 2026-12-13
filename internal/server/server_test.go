package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/dimetron/web-term/internal/server"
	"github.com/dimetron/web-term/internal/session"
	"github.com/dimetron/web-term/internal/session/sessiontest"
)

const testToken = "test-token-0123456789abcdef"

// env is a running server with scriptable shells.
type env struct {
	ts     *httptest.Server
	shells chan *sessiontest.Shell
	reg    *session.Registry
}

func newEnv(t *testing.T, opts session.Options) *env {
	t.Helper()
	if opts.IdleTTL == 0 {
		opts.IdleTTL = time.Minute
	}
	e := &env{shells: make(chan *sessiontest.Shell, 16)}
	e.reg = session.NewRegistry(func() (session.Shell, error) {
		sh := sessiontest.New()
		e.shells <- sh
		return sh, nil
	}, opts)

	srv, err := server.New(server.Config{
		Addr:     "127.0.0.1:0",
		Token:    testToken,
		Sessions: e.reg,
		Static: fstest.MapFS{
			"index.html": {Data: []byte("<!doctype html><title>webterm</title>")},
			"app.js":     {Data: []byte("// app")},
		},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	e.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		e.ts.Close()
		e.reg.Close()
	})
	return e
}

// login returns a client that has traded the token for the session cookie.
func (e *env) login(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	resp := get(t, client, e.ts.URL+"/?token="+testToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: status %d, want 200", resp.StatusCode)
	}
	return client
}

func get(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestNewValidatesConfig(t *testing.T) {
	reg := session.NewRegistry(nil, session.Options{})
	t.Cleanup(reg.Close)
	static := fstest.MapFS{}

	tests := []struct {
		name string
		cfg  server.Config
	}{
		{"empty token", server.Config{Sessions: reg, Static: static}},
		{"nil sessions", server.Config{Token: "t", Static: static}},
		{"nil static", server.Config{Token: "t", Sessions: reg}},
		{"cert without key", server.Config{Token: "t", Sessions: reg, Static: static, TLSCert: "c.pem"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := server.New(tt.cfg); err == nil {
				t.Error("New succeeded, want an error")
			}
		})
	}
}

func TestHealthNeedsNoAuth(t *testing.T) {
	e := newEnv(t, session.Options{})
	resp := get(t, http.DefaultClient, e.ts.URL+"/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestRoutesRequireAuth(t *testing.T) {
	e := newEnv(t, session.Options{})

	for _, path := range []string{"/", "/app.js", "/ws", "/?token=wrong", "/app.js?token=" + testToken} {
		t.Run(path, func(t *testing.T) {
			resp := get(t, http.DefaultClient, e.ts.URL+path)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.StatusCode)
			}
			body, _ := io.ReadAll(resp.Body)
			if strings.Contains(string(body), testToken) {
				t.Error("the 401 body leaks the token")
			}
		})
	}
	if n := e.reg.Len(); n != 0 {
		t.Errorf("%d sessions were started by unauthenticated requests", n)
	}
}

func TestTokenIsTradedForCookie(t *testing.T) {
	e := newEnv(t, session.Options{})
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	resp := get(t, noRedirect, e.ts.URL+"/?token="+testToken)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("Location = %q, want %q so the token leaves the address bar", loc, "/")
	}

	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	c := cookies[0]
	if !strings.HasPrefix(c.Name, "webterm_") || c.Name == "webterm_" {
		t.Errorf("cookie name = %q, want webterm_<port>", c.Name)
	}
	if !c.HttpOnly {
		t.Error("cookie is readable by scripts; want HttpOnly")
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Errorf("SameSite = %v, want Strict", c.SameSite)
	}
}

func TestAuthenticatedStaticAndHeaders(t *testing.T) {
	e := newEnv(t, session.Options{})
	client := e.login(t)

	resp := get(t, client, e.ts.URL+"/app.js")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": "default-src 'self'",
	} {
		if got := resp.Header.Get(header); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want it to contain %q", header, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// WebSocket
// ---------------------------------------------------------------------------

type control struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Resumed bool   `json:"resumed"`
	Code    *int   `json:"code"`
	Message string `json:"message"`
}

func (e *env) dial(t *testing.T, client *http.Client, sessionID string) *websocket.Conn {
	t.Helper()
	url := e.ts.URL + "/ws"
	if sessionID != "" {
		url += "?session=" + sessionID
	}
	conn, resp, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{HTTPClient: client})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func readControl(t *testing.T, conn *websocket.Conn) control {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read control frame: %v", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg control
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("control frame %q: %v", data, err)
		}
		return msg
	}
}

// readOutput reads binary frames until they contain want.
func readOutput(t *testing.T, conn *websocket.Conn, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read output: %v (have %q, want %q)", err, got.String(), want)
		}
		if typ == websocket.MessageBinary {
			got.Write(data)
		}
	}
	return got.String()
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWebSocketRejectsCrossOrigin(t *testing.T) {
	e := newEnv(t, session.Options{})
	client := e.login(t)

	// The cookie is present, as it would be in a victim's browser; only the
	// Origin header gives the attacking page away.
	_, resp, err := websocket.Dial(t.Context(), e.ts.URL+"/ws", &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err == nil {
		t.Fatal("cross-origin dial succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("response = %v, want 403", resp)
	}
	if n := e.reg.Len(); n != 0 {
		t.Errorf("%d sessions started by a cross-origin request", n)
	}
}

func TestWebSocketRoundTrip(t *testing.T) {
	e := newEnv(t, session.Options{})
	conn := e.dial(t, e.login(t), "")

	hello := readControl(t, conn)
	if hello.Type != "session" || hello.ID == "" || hello.Resumed {
		t.Fatalf("first frame = %+v, want a new session announcement", hello)
	}
	sh := <-e.shells

	// Output: bytes that are not valid UTF-8 on their own must arrive intact,
	// which is the point of binary frames. "é" is split across two reads.
	sh.Emit("caf\xc3")
	sh.Emit("\xa9 \x1b[1mbold\x1b[0m")
	if got, want := readOutput(t, conn, "bold\x1b[0m"), "café \x1b[1mbold\x1b[0m"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}

	// Input: binary frames reach the shell verbatim.
	if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("ls -la\r")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "input to reach the shell", func() bool { return sh.Input() == "ls -la\r" })

	// Resize, plus frames that must be ignored rather than typed into the shell.
	for _, frame := range []string{
		`{"type":"resize","cols":120,"rows":40}`,
		`{"type":"resize","cols":0,"rows":40}`,
		`{"type":"input","data":"rm -rf /\r"}`,
		`not json`,
	} {
		if err := conn.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "resize to reach the shell", func() bool { return len(sh.Resizes()) == 1 })
	if got := sh.Resizes()[0]; got != [2]int{120, 40} {
		t.Errorf("resize = %v, want [120 40]", got)
	}

	// Exit: the client is told the code, then the socket closes normally.
	sh.Exit(42)
	bye := readControl(t, conn)
	if bye.Type != "exit" || bye.Code == nil || *bye.Code != 42 {
		t.Errorf("exit frame = %+v, want exit with code 42", bye)
	}
	_, _, err := conn.Read(t.Context())
	if got := websocket.CloseStatus(err); got != websocket.StatusNormalClosure {
		t.Errorf("close status = %v, want normal closure", got)
	}
	if got := sh.Input(); got != "ls -la\r" {
		t.Errorf("shell input = %q: a text frame was typed into the shell", got)
	}
}

func TestWebSocketReattachReplaysOutput(t *testing.T) {
	e := newEnv(t, session.Options{})
	client := e.login(t)

	first := e.dial(t, client, "")
	id := readControl(t, first).ID
	sh := <-e.shells
	sh.Emit("line one\r\n")
	readOutput(t, first, "line one")
	_ = first.Close(websocket.StatusGoingAway, "reload")

	// Printed while nobody is attached.
	sh.Emit("line two\r\n")

	second := e.dial(t, client, id)
	hello := readControl(t, second)
	if !hello.Resumed || hello.ID != id {
		t.Fatalf("reattach frame = %+v, want session %s resumed", hello, id)
	}
	if got, want := readOutput(t, second, "line two"), "line one\r\nline two\r\n"; got != want {
		t.Errorf("replay = %q, want %q", got, want)
	}
	if n := e.reg.Len(); n != 1 {
		t.Errorf("registry holds %d sessions, want 1", n)
	}
}

func TestWebSocketSecondAttachTakesOver(t *testing.T) {
	e := newEnv(t, session.Options{})
	client := e.login(t)

	first := e.dial(t, client, "")
	id := readControl(t, first).ID
	second := e.dial(t, client, id)
	readControl(t, second)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := first.Read(ctx)
	if got := websocket.CloseStatus(err); got != 4001 {
		t.Errorf("first connection close status = %v (%v), want 4001", got, err)
	}

	// The session survives the takeover and serves the new connection.
	sh := <-e.shells
	sh.Emit("still here")
	readOutput(t, second, "still here")
}

func TestWebSocketReportsSessionLimit(t *testing.T) {
	e := newEnv(t, session.Options{MaxSessions: 1})
	client := e.login(t)

	first := e.dial(t, client, "")
	readControl(t, first)

	second := e.dial(t, client, "")
	if msg := readControl(t, second); msg.Type != "error" || !strings.Contains(msg.Message, "too many sessions") {
		t.Errorf("frame = %+v, want a too-many-sessions error", msg)
	}
}
