package server_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/dimetron/web-term/internal/server"
	"github.com/dimetron/web-term/internal/session"
	"github.com/dimetron/web-term/internal/session/sessiontest"
)

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestIsLoopback(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:7681", true},
		{"127.8.9.10:80", true},
		{"[::1]:7681", true},
		{"localhost:7681", true},
		{"0.0.0.0:7681", false},
		{":7681", false},
		{"[::]:7681", false},
		{"192.168.1.10:7681", false},
		{"example.com:7681", false},
		{"no-port", false},
	}
	for _, tt := range tests {
		if got := server.IsLoopback(tt.addr); got != tt.want {
			t.Errorf("IsLoopback(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

func TestNewTokenIsRandom(t *testing.T) {
	a, err := server.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := server.NewToken()
	if len(a) != 64 {
		t.Errorf("token length = %d, want 64 hex chars (256 bits)", len(a))
	}
	if a == b {
		t.Error("two tokens are identical")
	}
}

// Serve must come back promptly on cancellation even with a terminal
// attached, taking the shell down with it.
func TestServeShutsDownWithAttachedClient(t *testing.T) {
	shells := make(chan *sessiontest.Shell, 1)
	reg := session.NewRegistry(func() (session.Shell, error) {
		sh := sessiontest.New()
		shells <- sh
		return sh, nil
	}, session.Options{IdleTTL: time.Minute})

	srv, err := server.New(server.Config{
		Addr:     "127.0.0.1:0",
		Token:    testToken,
		Sessions: reg,
		Static:   fstest.MapFS{"index.html": {Data: []byte("ok")}},
		Logger:   discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ln, err := srv.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, ln) }()

	// The printed URL must work as given.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	entry := srv.URL(ln)
	resp := get(t, client, entry)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET printed URL: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)

	u, _ := url.Parse(entry)
	conn, wsResp, err := websocket.Dial(ctx, "http://"+u.Host+"/ws", &websocket.DialOptions{HTTPClient: client})
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // test cleanup
	readControl(t, conn)
	sh := <-shells

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}

	select {
	case <-sh.Done():
	default:
		t.Error("the shell outlived the server")
	}
	if _, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
		t.Error("the listener is still accepting connections")
	}
}
