// Package server serves the web terminal: the embedded browser client over
// HTTP and terminal sessions over WebSocket.
//
// A terminal in a browser is remote code execution by design, so every route
// except the health check requires the access token (see auth.go), and the
// WebSocket upgrade additionally requires a same-origin request.
package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/dimetron/web-term/internal/session"
)

const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	// shutdownGrace is how long in-flight requests get to finish. It is short
	// on purpose: nothing here is long-running except terminals, which are
	// ended explicitly, and http.Server.Shutdown would otherwise wait several
	// seconds on connections a browser opened speculatively and never used.
	shutdownGrace = 2 * time.Second
)

// Config configures a Server.
type Config struct {
	// Addr is the TCP address to listen on, e.g. "127.0.0.1:7681".
	Addr string
	// Token is the access token. It must not be empty.
	Token string
	// Sessions provides the terminal sessions. The server closes it on shutdown.
	Sessions *session.Registry
	// Static is the browser client's file tree, with index.html at its root.
	Static fs.FS
	// TLSCert and TLSKey enable HTTPS when both are set.
	TLSCert, TLSKey string
	// Logger receives lifecycle events. Terminal input and output are never
	// logged. Nil means slog.Default().
	Logger *slog.Logger
}

// Server is the web terminal HTTP server.
type Server struct {
	cfg     Config
	log     *slog.Logger
	handler http.Handler
}

// New validates cfg and returns a Server.
func New(cfg Config) (*Server, error) {
	switch {
	case cfg.Token == "":
		return nil, errors.New("server: empty access token")
	case cfg.Sessions == nil:
		return nil, errors.New("server: nil session registry")
	case cfg.Static == nil:
		return nil, errors.New("server: nil static file system")
	case (cfg.TLSCert == "") != (cfg.TLSKey == ""):
		return nil, errors.New("server: TLS needs both a certificate and a key")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	s := &Server{cfg: cfg, log: cfg.Logger}
	s.handler = s.routes()
	return s, nil
}

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)

	protected := http.NewServeMux()
	protected.HandleFunc("GET /ws", s.handleWS)
	protected.Handle("GET /", http.FileServerFS(s.cfg.Static))
	mux.Handle("/", s.requireAuth(protected))

	return securityHeaders(mux)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintln(w, "ok")
}

// securityHeaders sets headers that confine the page: scripts and connections
// only from this origin, no framing, no referrer leaking the URL.
func securityHeaders(next http.Handler) http.Handler {
	const csp = "default-src 'self'; " +
		"style-src 'self' 'unsafe-inline'; " + // xterm.js positions cells with inline styles
		"img-src 'self' data: blob:; " +
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tls() bool { return s.cfg.TLSCert != "" }

// Listen binds the configured address. Splitting it from Serve lets a caller
// learn the real address (and print a URL) before requests are accepted.
func (s *Server) Listen(ctx context.Context) (net.Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("server: listen: %w", err)
	}
	return ln, nil
}

// URL returns the address a browser should open for ln, including the access
// token. The token is consumed on first load and replaced by a cookie.
func (s *Server) URL(ln net.Listener) string {
	scheme := "http"
	if s.tls() {
		scheme = "https"
	}
	u := url.URL{Scheme: scheme, Host: browsableHost(ln.Addr()), Path: "/"}
	u.RawQuery = url.Values{tokenParam: {s.cfg.Token}}.Encode()
	return u.String()
}

// browsableHost turns a listener address into a host a browser can reach:
// a wildcard bind is reachable through loopback.
func browsableHost(addr net.Addr) string {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return addr.String()
	}
	if tcp.IP.IsUnspecified() {
		return net.JoinHostPort("localhost", fmt.Sprint(tcp.Port))
	}
	return tcp.String()
}

// Serve accepts connections on ln until ctx is cancelled, then shuts down:
// it stops accepting, ends every terminal session, and waits briefly for
// in-flight requests. A shutdown requested through ctx is not an error.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	// connCtx is the parent of every request context. Cancelling it is what
	// ends WebSocket handlers, which http.Server.Shutdown does not wait for or
	// interrupt once the connection is hijacked.
	connCtx, cancelConns := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelConns()

	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return connCtx },
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}

	errc := make(chan error, 1)
	go func() {
		if s.tls() {
			errc <- srv.ServeTLS(ln, s.cfg.TLSCert, s.cfg.TLSKey)
		} else {
			errc <- srv.Serve(ln)
		}
	}()

	select {
	case err := <-errc:
		s.cfg.Sessions.Close()
		return fmt.Errorf("server: serve: %w", err)
	case <-ctx.Done():
	}

	s.log.Info("shutting down")
	cancelConns()
	s.cfg.Sessions.Close()

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// Out of patience: drop whatever is still open.
		_ = srv.Close()
	}
	return nil
}
