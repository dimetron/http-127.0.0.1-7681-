// Package session keeps terminal sessions alive independently of the
// connections attached to them.
//
// A [Session] owns a running [Shell] and a bounded replay buffer of its recent
// output. A browser that reloads or loses its network reattaches by ID and is
// replayed what it missed; the [Registry] reaps sessions nobody returns to.
package session

import (
	"context"
	"io"
	"sync"
	"time"
)

// Terminal size bounds. A browser can report nonsense (zero columns while a
// tab is hidden, huge values from a broken layout), so sizes are clamped.
const (
	MinCols = 2
	MaxCols = 1000
	MinRows = 1
	MaxRows = 1000
)

const readBufSize = 32 * 1024

// Shell is the process a session drives. *ptyshell.Shell implements it.
type Shell interface {
	io.ReadWriteCloser
	// Resize sets the terminal size.
	Resize(cols, rows int) error
	// Done is closed when the process has exited.
	Done() <-chan struct{}
	// ExitCode is valid after Done is closed.
	ExitCode() int
}

// Chunk is a piece of session output.
type Chunk struct {
	// Data is the output starting at the requested cursor.
	Data []byte
	// Next is the cursor to pass to the following Output call.
	Next int64
	// Dropped reports that output between the requested cursor and Data was
	// discarded because it had fallen out of the replay buffer.
	Dropped bool
	// Restore is set along with Dropped when the discarded output left the
	// terminal in non-default modes (mouse reporting, alternate screen, …).
	// Written to a reset terminal ahead of Data, it re-establishes them.
	Restore []byte
}

// Session is one running shell plus the replay buffer of its output.
type Session struct {
	id          string
	shell       Shell
	replayLimit int
	onDetach    func(*Session)

	mu       sync.Mutex
	buf      []byte        // most recent output, at most replayLimit bytes
	offset   int64         // stream position of buf[0]
	trimmed  modeTracker   // terminal modes as of offset
	notify   chan struct{} // closed and replaced whenever output state changes
	finished bool          // the shell's output has ended

	gen        uint64        // bumped on every Attach
	evict      chan struct{} // closed when the current attachment is replaced
	attached   bool
	detachedAt time.Time

	cols, rows int
	repaint    bool // next Resize must force a redraw

	done chan struct{} // closed once output has ended
}

func newSession(id string, shell Shell, replayLimit int, onDetach func(*Session)) *Session {
	s := &Session{
		id:          id,
		shell:       shell,
		replayLimit: replayLimit,
		onDetach:    onDetach,
		notify:      make(chan struct{}),
		done:        make(chan struct{}),
		detachedAt:  time.Now(),
	}
	go s.pump()
	return s
}

// ID returns the session's unguessable identifier.
func (s *Session) ID() string { return s.id }

// Done is closed when the shell has exited and all of its output is buffered.
func (s *Session) Done() <-chan struct{} { return s.done }

// ExitCode reports the shell's exit status; valid after Done is closed.
func (s *Session) ExitCode() int { return s.shell.ExitCode() }

// pump is the only reader of the shell. It runs until the shell's output ends.
func (s *Session) pump() {
	buf := make([]byte, readBufSize)
	for {
		n, err := s.shell.Read(buf)
		if n > 0 {
			s.append(buf[:n])
		}
		if err != nil {
			break
		}
	}
	// Reap the process: a read error does not by itself mean it has exited.
	_ = s.shell.Close()

	s.mu.Lock()
	s.finished = true
	s.wake()
	s.mu.Unlock()
	close(s.done)
}

func (s *Session) append(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.buf = append(s.buf, p...)
	if over := len(s.buf) - s.replayLimit; over > 0 {
		// Copy down rather than re-slice, so the backing array cannot grow
		// without bound behind a sliding window.
		s.trimmed.feed(s.buf[:over])
		n := copy(s.buf, s.buf[over:])
		s.buf = s.buf[:n]
		s.offset += int64(over)
	}
	s.wake()
}

// wake releases every Output call waiting for news. Callers hold s.mu.
func (s *Session) wake() {
	close(s.notify)
	s.notify = make(chan struct{})
}

// Output returns the output at cursor, blocking until there is some. A cursor
// of zero replays everything the session still holds. It returns io.EOF once
// the shell has exited and the caller has read all of its output, and the
// context's error if ctx ends first.
func (s *Session) Output(ctx context.Context, cursor int64) (Chunk, error) {
	for {
		s.mu.Lock()
		var dropped bool
		var restore []byte
		if cursor < s.offset {
			cursor, dropped = s.offset, true
			restore = s.trimmed.restore()
		}
		if end := s.offset + int64(len(s.buf)); cursor < end {
			data := append([]byte(nil), s.buf[cursor-s.offset:]...)
			s.mu.Unlock()
			return Chunk{Data: data, Next: end, Dropped: dropped, Restore: restore}, nil
		}
		if s.finished {
			s.mu.Unlock()
			return Chunk{Next: cursor}, io.EOF
		}
		wait := s.notify
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return Chunk{Next: cursor}, ctx.Err()
		case <-wait:
		}
	}
}

// Write sends input to the shell.
func (s *Session) Write(p []byte) (int, error) { return s.shell.Write(p) }

// Resize applies a client-reported terminal size, clamped to sane bounds.
//
// The first resize after an Attach forces a redraw even when the size is
// unchanged: setting the same size raises no SIGWINCH, so a full-screen
// program would otherwise leave a reattached client looking at stale output
// until the next keystroke. Shrinking by one row first makes the size change.
func (s *Session) Resize(cols, rows int) error {
	cols = min(max(cols, MinCols), MaxCols)
	rows = min(max(rows, MinRows), MaxRows)

	s.mu.Lock()
	defer s.mu.Unlock()

	nudge := s.repaint && cols == s.cols && rows == s.rows && rows > MinRows
	s.repaint = false
	if !nudge && cols == s.cols && rows == s.rows {
		return nil
	}
	if nudge {
		if err := s.shell.Resize(cols, rows-1); err != nil {
			return err
		}
	}
	if err := s.shell.Resize(cols, rows); err != nil {
		return err
	}
	s.cols, s.rows = cols, rows
	return nil
}

// Attach registers a new connection as the session's only client. It returns
// a token to pass to Detach and a channel that is closed if a later Attach
// takes the session over.
func (s *Session) Attach() (gen uint64, evicted <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.evict != nil {
		close(s.evict)
	}
	s.gen++
	s.evict = make(chan struct{})
	s.attached = true
	s.repaint = true
	return s.gen, s.evict
}

// Detach releases the attachment made by the Attach call that returned gen.
// It does nothing if a newer Attach has since taken over.
func (s *Session) Detach(gen uint64) {
	s.mu.Lock()
	if gen != s.gen || !s.attached {
		s.mu.Unlock()
		return
	}
	s.attached = false
	s.evict = nil
	s.detachedAt = time.Now()
	s.mu.Unlock()

	if s.onDetach != nil {
		s.onDetach(s)
	}
}

// idleSince reports how long the session has had no client attached.
func (s *Session) idleSince(now time.Time) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attached {
		return 0, false
	}
	return now.Sub(s.detachedAt), true
}

// touch restarts the idle clock.
func (s *Session) touch(now time.Time) {
	s.mu.Lock()
	s.detachedAt = now
	s.mu.Unlock()
}

// close terminates the shell. The pump notices and finishes the session.
func (s *Session) close() { _ = s.shell.Close() }
