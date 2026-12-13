package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/dimetron/web-term/internal/cli"
)

func run(t *testing.T, args ...string) (stdout string, err error) {
	t.Helper()
	var out bytes.Buffer
	err = cli.Execute(t.Context(), args, &out, io.Discard)
	return out.String(), err
}

func TestVersion(t *testing.T) {
	out, err := run(t, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "webterm ") {
		t.Errorf("output = %q, want it to start with %q", out, "webterm ")
	}
}

func TestServeRejectsBadFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"wildcard bind", []string{"serve", "--addr", "0.0.0.0:0"}, "--allow-remote"},
		{"empty host bind", []string{"serve", "--addr", ":0"}, "--allow-remote"},
		{"lan bind", []string{"serve", "--addr", "192.168.1.5:0"}, "--allow-remote"},
		{"cert without key", []string{"serve", "--tls-cert", "c.pem"}, "together"},
		{"negative ttl", []string{"serve", "--session-ttl", "-1s"}, "--session-ttl"},
		{"zero sessions", []string{"serve", "--max-sessions", "0"}, "--max-sessions"},
		{"missing dir", []string{"serve", "--dir", "/nonexistent/webterm"}, "--dir"},
		{"bad log level", []string{"serve", "--addr", "127.0.0.1:0", "--log-level", "loud"}, "--log-level"},
		{"bad log format", []string{"serve", "--addr", "127.0.0.1:0", "--log-format", "xml"}, "--log-format"},
		{"missing command", []string{"serve", "--addr", "127.0.0.1:0", "--", "webterm-no-such-program"}, "not found"},
		{"stray argument", []string{"bogus"}, "unknown command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t, tt.args...)
			if err == nil {
				t.Fatal("command succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}

// TestServeEndToEnd drives the real thing: the CLI, a real PTY running
// /bin/sh, and a WebSocket client standing in for the browser.
func TestServeEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := cli.Execute(ctx, []string{
			"serve", "--addr", "127.0.0.1:0", "--log-level", "error", "--", "/bin/sh",
		}, stdoutW, io.Discard)
		_ = stdoutW.Close()
		done <- err
	}()

	// The first line on stdout is the URL, token included.
	line, err := bufio.NewReader(stdoutR).ReadString('\n')
	if err != nil {
		t.Fatalf("reading the URL from stdout: %v (serve: %v)", err, <-done)
	}
	go func() { _, _ = io.Copy(io.Discard, stdoutR) }()
	entry, err := url.Parse(strings.TrimSpace(line))
	if err != nil || entry.Query().Get("token") == "" {
		t.Fatalf("stdout line %q is not a URL with a token (err %v)", line, err)
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, entry.String(), nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", entry, err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "app.js") {
		t.Fatalf("index: status %d, body %q; want the embedded client", resp.StatusCode, page)
	}

	// Every asset the page loads must be embedded in the binary.
	for _, asset := range []string{
		"/app.js", "/style.css", "/favicon.svg",
		"/vendor/xterm/xterm.mjs", "/vendor/xterm/xterm.css",
		"/vendor/xterm/addon-fit.mjs", "/vendor/xterm/addon-webgl.mjs",
		"/vendor/xterm/addon-web-links.mjs", "/vendor/xterm/addon-unicode11.mjs",
	} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+entry.Host+asset, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", asset, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", asset, resp.StatusCode)
		}
	}

	conn, wsResp, err := websocket.Dial(ctx, "http://"+entry.Host+"/ws", &websocket.DialOptions{HTTPClient: client})
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // test cleanup

	send := func(typ websocket.MessageType, data string) {
		t.Helper()
		if err := conn.Write(ctx, typ, []byte(data)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	// The marker is computed by the shell, so matching it proves the command
	// ran rather than merely being echoed back by the terminal.
	send(websocket.MessageText, `{"type":"resize","cols":97,"rows":31}`)
	send(websocket.MessageBinary, "echo marker-$((6*7)); stty size; exit 5\r")

	readCtx, readCancel := context.WithTimeout(ctx, 15*time.Second)
	defer readCancel()
	var output, controls strings.Builder
	for {
		typ, data, err := conn.Read(readCtx)
		if err != nil {
			if got := websocket.CloseStatus(err); got != websocket.StatusNormalClosure {
				t.Fatalf("connection ended with %v, want normal closure\noutput: %q", err, output.String())
			}
			break
		}
		if typ == websocket.MessageBinary {
			output.Write(data)
		} else {
			controls.Write(data)
			controls.WriteByte('\n')
		}
	}

	for _, want := range []string{"marker-42", "31 97"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("terminal output lacks %q\noutput: %q", want, output.String())
		}
	}
	for _, want := range []string{`"type":"session"`, `"type":"exit","code":5`} {
		if !strings.Contains(controls.String(), want) {
			t.Errorf("control frames lack %s\ncontrols: %s", want, controls.String())
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve returned %v after cancellation, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not shut down")
	}
}
