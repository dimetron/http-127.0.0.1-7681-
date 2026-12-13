package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Defaults applied by NewRegistry to zero-valued Options fields.
const (
	DefaultMaxSessions = 16
	DefaultReplayBytes = 1 << 20 // 1 MiB
)

// ErrTooManySessions is returned when the registry is at its session limit.
var ErrTooManySessions = errors.New("session: too many sessions")

// ErrClosed is returned by a registry that has been closed.
var ErrClosed = errors.New("session: registry closed")

// StartFunc launches the shell for a new session.
type StartFunc func() (Shell, error)

// Options tunes a Registry.
type Options struct {
	// MaxSessions caps concurrently running sessions.
	MaxSessions int
	// ReplayBytes caps the output each session keeps for reattaching clients.
	ReplayBytes int
	// IdleTTL is how long a session survives with no client attached. Zero
	// ends a session as soon as its client disconnects.
	IdleTTL time.Duration
}

// Registry owns the running sessions.
type Registry struct {
	start StartFunc
	opts  Options

	mu       sync.Mutex
	sessions map[string]*Session
	closed   bool

	stop     chan struct{}
	stopOnce sync.Once
}

// NewRegistry returns a registry that starts shells with start.
func NewRegistry(start StartFunc, opts Options) *Registry {
	if opts.MaxSessions <= 0 {
		opts.MaxSessions = DefaultMaxSessions
	}
	if opts.ReplayBytes <= 0 {
		opts.ReplayBytes = DefaultReplayBytes
	}
	r := &Registry{
		start:    start,
		opts:     opts,
		sessions: make(map[string]*Session),
		stop:     make(chan struct{}),
	}
	if opts.IdleTTL > 0 {
		go r.janitor()
	}
	return r
}

// Open returns the live session named id, or starts a new one when id is
// empty or unknown. An ID is never taken from the caller: a new session always
// gets a freshly minted one, so a client cannot choose or predict it. resumed
// reports whether an existing session was returned.
func (r *Registry) Open(id string) (s *Session, resumed bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil, false, ErrClosed
	}
	if s, ok := r.sessions[id]; ok {
		select {
		case <-s.Done():
			// Exited but not yet reaped: start afresh below.
		default:
			// Restart the idle clock so the janitor cannot reap the session
			// between this lookup and the caller's Attach.
			s.touch(time.Now())
			return s, true, nil
		}
	}
	if len(r.sessions) >= r.opts.MaxSessions {
		return nil, false, ErrTooManySessions
	}

	newID, err := newID()
	if err != nil {
		return nil, false, err
	}
	shell, err := r.start()
	if err != nil {
		return nil, false, fmt.Errorf("session: start shell: %w", err)
	}

	s = newSession(newID, shell, r.opts.ReplayBytes, r.detached)
	r.sessions[newID] = s
	go r.forgetWhenDone(s)
	return s, false, nil
}

// Len reports the number of running sessions.
func (r *Registry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// Close terminates every session and waits for their shells to exit.
func (r *Registry) Close() {
	r.stopOnce.Do(func() { close(r.stop) })

	r.mu.Lock()
	r.closed = true
	sessions := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	r.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Go(func() {
			s.close()
			<-s.Done()
		})
	}
	wg.Wait()
}

func (r *Registry) forgetWhenDone(s *Session) {
	<-s.Done()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.id] == s {
		delete(r.sessions, s.id)
	}
}

// detached runs when a session loses its client.
func (r *Registry) detached(s *Session) {
	if r.opts.IdleTTL <= 0 {
		s.close()
	}
}

func (r *Registry) janitor() {
	ticker := time.NewTicker(min(r.opts.IdleTTL/2, 30*time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case now := <-ticker.C:
			r.reap(now)
		}
	}
}

// reap closes sessions that have been unattached for longer than IdleTTL.
func (r *Registry) reap(now time.Time) {
	r.mu.Lock()
	var expired []*Session
	for id, s := range r.sessions {
		if idle, ok := s.idleSince(now); ok && idle >= r.opts.IdleTTL {
			// Removed under the lock so Open cannot hand out a session that
			// is about to be closed.
			delete(r.sessions, id)
			expired = append(expired, s)
		}
	}
	r.mu.Unlock()

	for _, s := range expired {
		s.close()
	}
}

func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("session: generate id: %w", err)
	}
	return hex.EncodeToString(b), nil
}
