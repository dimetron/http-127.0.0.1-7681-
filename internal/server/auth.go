package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
)

const (
	// tokenParam is the query parameter that carries the token on first load.
	tokenParam = "token"
	// cookiePrefix is completed with the port: browsers scope cookies by host
	// but not by port, so two servers on one machine would otherwise overwrite
	// each other's cookie.
	cookiePrefix = "webterm_"
)

// NewToken returns a random 256-bit access token, hex encoded.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("server: generate token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// IsLoopback reports whether a listen address is reachable only from this
// machine. A hostname other than "localhost" is treated as not loopback.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireAuth admits requests that carry the access token.
//
// The token arrives once, in the URL the CLI prints. That request trades it
// for an HttpOnly, SameSite=Strict cookie and redirects to the bare path, so
// the token does not stay in the address bar or the history, and page scripts
// can never read it. Every later request, including the WebSocket upgrade,
// authenticates with the cookie.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := cookieName(r)

		if got := r.URL.Query().Get(tokenParam); got != "" && r.URL.Path == "/" {
			if !s.tokenOK(got) {
				s.unauthorized(w, r)
				return
			}
			//nolint:gosec // Secure is set whenever the server speaks TLS; plain HTTP is the loopback default
			http.SetCookie(w, &http.Cookie{
				Name:     name,
				Value:    s.cfg.Token,
				Path:     "/",
				HttpOnly: true,
				Secure:   s.tls(),
				SameSite: http.SameSiteStrictMode,
			})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}

		c, err := r.Cookie(name)
		if err != nil || !s.tokenOK(c.Value) {
			s.unauthorized(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tokenOK(got string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) == 1
}

func (s *Server) unauthorized(w http.ResponseWriter, r *http.Request) {
	s.log.Warn("unauthorized request", "path", r.URL.Path, "remote", r.RemoteAddr)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = fmt.Fprintln(w, "401 unauthorized: open the URL printed by `webterm serve` (it carries the access token).")
}

func cookieName(r *http.Request) string {
	_, port, err := net.SplitHostPort(r.Host)
	if err != nil || port == "" {
		port = "default"
	}
	return cookiePrefix + strings.Map(func(c rune) rune {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' {
			return c
		}
		return -1
	}, port)
}
