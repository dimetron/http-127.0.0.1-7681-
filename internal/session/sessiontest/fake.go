// Package sessiontest provides a scriptable in-memory session.Shell for tests.
package sessiontest

import (
	"io"
	"sync"
)

// Shell is a fake session.Shell. Output is whatever the test feeds it with
// Emit; input written to it is recorded.
type Shell struct {
	out  chan []byte
	done chan struct{}
	once sync.Once

	mu      sync.Mutex
	input   []byte
	resizes [][2]int
	code    int
}

// New returns a running fake shell.
func New() *Shell {
	return &Shell{out: make(chan []byte, 64), done: make(chan struct{})}
}

// Emit makes the shell print p.
func (s *Shell) Emit(p string) { s.out <- []byte(p) }

// Exit makes the shell exit with code.
func (s *Shell) Exit(code int) {
	s.once.Do(func() {
		s.mu.Lock()
		s.code = code
		s.mu.Unlock()
		close(s.done)
	})
}

// Input returns everything written to the shell so far.
func (s *Shell) Input() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.input)
}

// Resizes returns every size applied, as {cols, rows} pairs.
func (s *Shell) Resizes() [][2]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][2]int(nil), s.resizes...)
}

// Read implements io.Reader. Pending output is drained before EOF.
func (s *Shell) Read(p []byte) (int, error) {
	select {
	case b := <-s.out:
		return copy(p, b), nil
	default:
	}
	select {
	case b := <-s.out:
		return copy(p, b), nil
	case <-s.done:
		return 0, io.EOF
	}
}

// Write implements io.Writer.
func (s *Shell) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input = append(s.input, p...)
	return len(p), nil
}

// Resize records the size.
func (s *Shell) Resize(cols, rows int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resizes = append(s.resizes, [2]int{cols, rows})
	return nil
}

// Close makes the shell exit, as a hangup would.
func (s *Shell) Close() error {
	s.Exit(-1)
	return nil
}

// Done is closed once the shell has exited.
func (s *Shell) Done() <-chan struct{} { return s.done }

// ExitCode returns the code passed to Exit.
func (s *Shell) ExitCode() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.code
}
