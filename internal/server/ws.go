package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/dimetron/web-term/internal/session"
)

// Wire protocol, one WebSocket per attached terminal.
//
// Binary frames carry terminal bytes, verbatim, in both directions: PTY output
// to the browser and keystrokes back. Keeping them out of JSON means a UTF-8
// sequence split across two reads needs no special handling (xterm.js decodes
// a byte stream) and no base64 or escaping overhead.
//
// Text frames carry JSON control messages:
//
//	client -> server  {"type":"resize","cols":120,"rows":40}
//	server -> client  {"type":"session","id":"…","resumed":true}   first frame
//	server -> client  {"type":"exit","code":0}                     shell exited
//	server -> client  {"type":"error","message":"…"}
type controlMessage struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Resumed bool   `json:"resumed,omitempty"`
	Cols    int    `json:"cols,omitempty"`
	Rows    int    `json:"rows,omitempty"`
	Code    *int   `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

const (
	wsWriteTimeout = 10 * time.Second
	wsPingInterval = 30 * time.Second
	// wsReadLimit bounds one inbound frame; a large paste arrives as one.
	wsReadLimit = 1 << 20

	// Application close codes (4000-4999 are reserved for private use).
	closeTakenOver websocket.StatusCode = 4001
)

// handleWS attaches a WebSocket to a session. The client names the session it
// wants in ?session=; an unknown or missing name gets a new shell. The name is
// not a credential: requireAuth has already run, and websocket.Accept rejects
// any cross-origin upgrade, so a page on another site cannot drive the shell
// even from a browser that holds the cookie.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.log.Warn("websocket upgrade rejected", "remote", r.RemoteAddr, "err", err)
		return
	}
	defer conn.CloseNow() //nolint:errcheck // best-effort cleanup after the close handshake
	conn.SetReadLimit(wsReadLimit)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	sess, resumed, err := s.cfg.Sessions.Open(r.URL.Query().Get("session"))
	if err != nil {
		s.log.Error("open session", "err", err)
		_ = writeControl(ctx, conn, controlMessage{Type: "error", Message: err.Error()})
		_ = conn.Close(websocket.StatusTryAgainLater, "cannot open session")
		return
	}
	gen, evicted := sess.Attach()
	defer sess.Detach(gen)

	log := s.log.With("session", sess.ID()[:8], "remote", r.RemoteAddr)
	log.Info("client attached", "resumed", resumed)
	defer log.Info("client detached")

	if err := writeControl(ctx, conn, controlMessage{Type: "session", ID: sess.ID(), Resumed: resumed}); err != nil {
		return
	}

	go func() {
		select {
		case <-ctx.Done():
		case <-evicted:
			_ = conn.Close(closeTakenOver, "session attached from another connection")
			cancel()
		}
	}()
	go keepAlive(ctx, conn, cancel)
	go func() {
		defer cancel()
		readInput(ctx, conn, sess)
	}()

	status, reason := writeOutput(ctx, conn, sess)
	_ = conn.Close(status, reason)
}

// writeOutput streams session output to the client until the shell exits or
// the connection ends, and returns the close status to send.
func writeOutput(ctx context.Context, conn *websocket.Conn, sess *session.Session) (websocket.StatusCode, string) {
	// A zero cursor replays everything the session still holds, which is what
	// repaints a browser that has just reloaded.
	var cursor int64
	for {
		chunk, err := sess.Output(ctx, cursor)
		if errors.Is(err, io.EOF) {
			code := sess.ExitCode()
			_ = writeControl(ctx, conn, controlMessage{Type: "exit", Code: &code})
			return websocket.StatusNormalClosure, "shell exited"
		}
		if err != nil {
			return websocket.StatusGoingAway, "server shutting down"
		}
		cursor = chunk.Next

		data := chunk.Data
		if len(chunk.Restore) > 0 {
			// One frame, so the client sees the modes and the output they
			// apply to together.
			data = append(chunk.Restore, data...)
		}

		wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
		err = conn.Write(wctx, websocket.MessageBinary, data)
		cancel()
		if err != nil {
			return websocket.StatusGoingAway, ""
		}
	}
}

// readInput forwards client frames to the session until the connection ends.
func readInput(ctx context.Context, conn *websocket.Conn, sess *session.Session) {
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			if _, err := sess.Write(data); err != nil {
				return
			}
			continue
		}

		var msg controlMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue // not our protocol; never feed it to the shell
		}
		if msg.Type == "resize" && msg.Cols > 0 && msg.Rows > 0 {
			_ = sess.Resize(msg.Cols, msg.Rows)
		}
	}
}

// keepAlive pings the client so a link that died without a close frame is
// noticed instead of pinning the session as "attached" forever.
func keepAlive(ctx context.Context, conn *websocket.Conn, cancel context.CancelFunc) {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pctx, pcancel := context.WithTimeout(ctx, wsWriteTimeout)
			err := conn.Ping(pctx)
			pcancel()
			if err != nil {
				cancel()
				return
			}
		}
	}
}

func writeControl(ctx context.Context, conn *websocket.Conn, msg controlMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, data)
}
