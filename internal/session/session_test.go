package session_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/web-term/internal/session"
	"github.com/dimetron/web-term/internal/session/sessiontest"
)

// harness is a registry whose shells the test can script.
type harness struct {
	*session.Registry
	shells chan *sessiontest.Shell
}

func newHarness(t *testing.T, opts session.Options) *harness {
	t.Helper()
	h := &harness{shells: make(chan *sessiontest.Shell, 32)}
	h.Registry = session.NewRegistry(func() (session.Shell, error) {
		sh := sessiontest.New()
		h.shells <- sh
		return sh, nil
	}, opts)
	t.Cleanup(h.Close)
	return h
}

// open starts a new session and returns it with its fake shell.
func (h *harness) open(t *testing.T) (*session.Session, *sessiontest.Shell) {
	t.Helper()
	s, resumed, err := h.Open("")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if resumed {
		t.Fatal("Open(\"\") resumed a session; want a new one")
	}
	return s, <-h.shells
}

// readUntil reads output from cursor until it contains want.
func readUntil(t *testing.T, s *session.Session, cursor int64, want string) (string, int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		chunk, err := s.Output(ctx, cursor)
		if err != nil {
			t.Fatalf("Output: %v (have %q, want substring %q)", err, got.String(), want)
		}
		got.Write(chunk.Data)
		cursor = chunk.Next
	}
	return got.String(), cursor
}

func TestOutputStreamsAndReplays(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, sh := h.open(t)

	sh.Emit("hello ")
	sh.Emit("world")
	got, cursor := readUntil(t, s, 0, "hello world")
	if got != "hello world" {
		t.Errorf("first read = %q, want %q", got, "hello world")
	}

	sh.Emit("!")
	if got, _ := readUntil(t, s, cursor, "!"); got != "!" {
		t.Errorf("incremental read = %q, want %q", got, "!")
	}

	// A reattaching client starts from zero and gets the whole buffer again.
	if got, _ := readUntil(t, s, 0, "!"); got != "hello world!" {
		t.Errorf("replay = %q, want %q", got, "hello world!")
	}
}

func TestOutputDropsBeyondReplayLimit(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute, ReplayBytes: 8})
	s, sh := h.open(t)

	sh.Emit("0123456789")
	sh.Emit("abcdef")
	readUntil(t, s, 10, "abcdef") // wait until both writes are buffered

	chunk, err := s.Output(t.Context(), 0)
	if err != nil {
		t.Fatalf("Output: %v", err)
	}
	if !chunk.Dropped {
		t.Error("Dropped = false, want true: the start fell out of the buffer")
	}
	if got, want := string(chunk.Data), "89abcdef"; got != want {
		t.Errorf("Data = %q, want the last 8 bytes %q", got, want)
	}
	if chunk.Next != 16 {
		t.Errorf("Next = %d, want 16", chunk.Next)
	}
}

func TestOutputRestoresModesTrimmedFromReplay(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute, ReplayBytes: 8})
	s, sh := h.open(t)

	// A full-screen program turns mouse reporting on once, then repaints
	// until that start-up output has left the buffer.
	sh.Emit("\x1b[?1000h\x1b[?1006h")
	sh.Emit("0123456789")
	readUntil(t, s, 16, "89") // wait until both writes are buffered

	chunk, err := s.Output(t.Context(), 0)
	if err != nil {
		t.Fatalf("Output: %v", err)
	}
	if got, want := string(chunk.Restore), "\x1b[?1000h\x1b[?1006h"; got != want {
		t.Errorf("Restore = %q, want %q", got, want)
	}
	if got, want := string(chunk.Data), "23456789"; got != want {
		t.Errorf("Data = %q, want %q", got, want)
	}

	// A client that is keeping up has seen the modes already.
	sh.Emit("ab")
	chunk, err = s.Output(t.Context(), chunk.Next)
	if err != nil {
		t.Fatalf("Output: %v", err)
	}
	if chunk.Dropped || chunk.Restore != nil {
		t.Errorf("Dropped = %v, Restore = %q for a caught-up cursor", chunk.Dropped, chunk.Restore)
	}
}

func TestOutputEOFAfterExitDeliversFinalOutput(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, sh := h.open(t)

	sh.Emit("bye")
	sh.Exit(3)
	<-s.Done()

	got, cursor := readUntil(t, s, 0, "bye")
	if got != "bye" {
		t.Errorf("output = %q, want %q", got, "bye")
	}
	if _, err := s.Output(t.Context(), cursor); !errors.Is(err, io.EOF) {
		t.Errorf("Output after exit: err = %v, want io.EOF", err)
	}
	if got := s.ExitCode(); got != 3 {
		t.Errorf("ExitCode = %d, want 3", got)
	}
}

func TestOutputHonoursContext(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, _ := h.open(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.Output(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestWriteReachesShell(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, sh := h.open(t)

	if _, err := s.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := sh.Input(); got != "ls\r" {
		t.Errorf("shell input = %q, want %q", got, "ls\r")
	}
}

func TestResize(t *testing.T) {
	tests := []struct {
		name  string
		sizes [][2]int // sizes sent after one Attach
		want  [][2]int // sizes the shell sees
	}{
		{"applies", [][2]int{{120, 40}}, [][2]int{{120, 40}}},
		{"drops duplicates", [][2]int{{120, 40}, {120, 40}, {100, 30}}, [][2]int{{120, 40}, {100, 30}}},
		{"clamps low", [][2]int{{0, 0}}, [][2]int{{session.MinCols, session.MinRows}}},
		{"clamps high", [][2]int{{99999, 99999}}, [][2]int{{session.MaxCols, session.MaxRows}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, session.Options{IdleTTL: time.Minute})
			s, sh := h.open(t)
			s.Attach()
			for _, sz := range tt.sizes {
				if err := s.Resize(sz[0], sz[1]); err != nil {
					t.Fatalf("Resize(%d, %d): %v", sz[0], sz[1], err)
				}
			}
			if got := sh.Resizes(); !slices.Equal(got, tt.want) {
				t.Errorf("shell saw %v, want %v", got, tt.want)
			}
		})
	}
}

// A reattaching client that reports the size the terminal already has must
// still trigger a redraw, which needs the size to actually change.
func TestResizeAfterReattachForcesRedraw(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, sh := h.open(t)

	gen, _ := s.Attach()
	if err := s.Resize(80, 24); err != nil {
		t.Fatal(err)
	}
	s.Detach(gen)

	s.Attach()
	if err := s.Resize(80, 24); err != nil {
		t.Fatal(err)
	}

	want := [][2]int{{80, 24}, {80, 23}, {80, 24}}
	if got := sh.Resizes(); !slices.Equal(got, want) {
		t.Errorf("shell saw %v, want %v", got, want)
	}
}

func TestAttachEvictsPreviousClient(t *testing.T) {
	h := newHarness(t, session.Options{IdleTTL: time.Minute})
	s, _ := h.open(t)

	gen1, evicted1 := s.Attach()
	_, evicted2 := s.Attach()

	select {
	case <-evicted1:
	default:
		t.Error("first attachment was not evicted by the second")
	}
	select {
	case <-evicted2:
		t.Error("second attachment was evicted")
	default:
	}

	// The evicted client's deferred Detach must not release the new attachment:
	// with a zero TTL that would end the session under the new client.
	s.Detach(gen1)
	select {
	case <-s.Done():
		t.Error("stale Detach ended the session")
	case <-time.After(20 * time.Millisecond):
	}
}
