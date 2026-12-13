package session_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dimetron/web-term/internal/session"
)

func waitDone(t *testing.T, s *session.Session) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
}

// waitLen waits for the registry to hold n sessions; removal after a session
// ends happens on another goroutine.
func waitLen(t *testing.T, r *session.Registry, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for r.Len() != n {
		if time.Now().After(deadline) {
			t.Fatalf("registry holds %d sessions, want %d", r.Len(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOpenResumesByID(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, _ := h.open(t)

	again, resumed, err := h.Open(s.ID())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !resumed || again != s {
		t.Errorf("Open(known id) = (%p, resumed=%v), want the same session %p resumed", again, resumed, s)
	}
}

func TestOpenNeverAdoptsClientChosenID(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})

	const chosen = "attacker-chosen-id"
	s, resumed, err := h.Open(chosen)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if resumed {
		t.Error("an unknown id was reported as resumed")
	}
	if s.ID() == chosen {
		t.Error("the registry adopted a client-supplied id")
	}
	if len(s.ID()) != 32 {
		t.Errorf("id %q is %d chars, want 32 hex chars", s.ID(), len(s.ID()))
	}
}

func TestOpenEnforcesMaxSessions(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute, MaxSessions: 2})
	h.open(t)
	_, sh := h.open(t)

	if _, _, err := h.Open(""); !errors.Is(err, session.ErrTooManySessions) {
		t.Fatalf("third Open: err = %v, want ErrTooManySessions", err)
	}

	// An exited session frees its slot.
	sh.Exit(0)
	waitLen(t, h.Registry, 1)
	if _, _, err := h.Open(""); err != nil {
		t.Errorf("Open after a session exited: %v", err)
	}
}

func TestExitedSessionIsNotResumed(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, sh := h.open(t)
	sh.Exit(0)
	waitDone(t, s)

	fresh, resumed, err := h.Open(s.ID())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if resumed || fresh.ID() == s.ID() {
		t.Error("an exited session was resumed")
	}
}

func TestZeroTTLEndsSessionOnDetach(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: 0})
	s, _ := h.open(t)

	gen, _ := s.Attach()
	s.Detach(gen)

	waitDone(t, s)
	waitLen(t, h.Registry, 0)
}

func TestIdleSessionIsReaped(t *testing.T) {
	// The janitor ticks at half the TTL, so this resolves in about 30ms.
	h := newHarness(t, session.Options{IdleTTL: 20 * time.Millisecond})

	attached, _ := h.open(t)
	attached.Attach()
	idle, _ := h.open(t)

	waitDone(t, idle)
	select {
	case <-attached.Done():
		t.Error("a session with a client attached was reaped")
	case <-time.After(60 * time.Millisecond):
	}
}

func TestCloseEndsSessionsAndRejectsOpen(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, _ := h.open(t)

	h.Close()

	select {
	case <-s.Done():
	default:
		t.Error("Close returned before the session ended")
	}
	if _, _, err := h.Open(""); !errors.Is(err, session.ErrClosed) {
		t.Errorf("Open after Close: err = %v, want ErrClosed", err)
	}
}
