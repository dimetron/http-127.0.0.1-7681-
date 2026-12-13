//go:build unix

// Package ptyshell runs a command attached to a pseudo-terminal.
//
// It is the only package in this module that spawns processes; everything
// above it talks to the [Shell] it returns.
package ptyshell

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

const (
	// killGrace is how long a hung-up process group gets before SIGKILL.
	killGrace = 2 * time.Second
	// drainGrace is how long the PTY stays open after the command exits, so a
	// reader can collect the last bytes it printed. It also bounds how long a
	// reader waits when a background job keeps the terminal open.
	drainGrace = 250 * time.Millisecond
)

// Options describes the process to start.
type Options struct {
	// Command is the program and its arguments. It must not be empty.
	Command []string
	// Dir is the working directory; empty means the caller's.
	Dir string
	// Env is the full environment; nil means the caller's plus terminal defaults.
	Env []string
	// Cols and Rows are the initial terminal size.
	Cols, Rows int
}

// Shell is a running process and the controlling end of its terminal.
type Shell struct {
	cmd  *exec.Cmd
	file *os.File

	done      chan struct{}
	exitCode  int
	closeOnce sync.Once
	fileOnce  sync.Once
}

// DefaultCommand returns the user's login shell, falling back to /bin/sh.
func DefaultCommand() []string {
	if sh := os.Getenv("SHELL"); sh != "" {
		return []string{sh}
	}
	return []string{"/bin/sh"}
}

// DefaultEnv returns the current environment with the variables a terminal
// application needs in order to detect a capable, true-colour terminal.
func DefaultEnv() []string {
	return append(os.Environ(),
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
	)
}

// Start launches the command on a new PTY.
func Start(opts Options) (*Shell, error) {
	if len(opts.Command) == 0 {
		return nil, errors.New("ptyshell: empty command")
	}

	// No context: the process lives as long as its session, not as long as the
	// request that happened to create it, and is ended through Close.
	cmd := exec.Command(opts.Command[0], opts.Command[1:]...) //nolint:gosec,noctx // running a user-chosen command is the purpose
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	if cmd.Env == nil {
		cmd.Env = DefaultEnv()
	}

	file, err := pty.StartWithSize(cmd, winsize(opts.Cols, opts.Rows))
	if err != nil {
		return nil, fmt.Errorf("ptyshell: start %q: %w", opts.Command[0], err)
	}

	s := &Shell{cmd: cmd, file: file, done: make(chan struct{})}
	go s.wait()
	return s, nil
}

func (s *Shell) wait() {
	err := s.cmd.Wait()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		s.exitCode = 0
	case errors.As(err, &exitErr):
		s.exitCode = exitErr.ExitCode()
	default:
		s.exitCode = -1
	}
	close(s.done)

	time.Sleep(drainGrace)
	s.closeFile()
}

func (s *Shell) closeFile() {
	s.fileOnce.Do(func() { _ = s.file.Close() })
}

// Read reads terminal output. It returns an error once the process has exited
// and its output is drained.
func (s *Shell) Read(p []byte) (int, error) { return s.file.Read(p) }

// Write sends input to the terminal.
func (s *Shell) Write(p []byte) (int, error) { return s.file.Write(p) }

// Resize sets the terminal size, which signals SIGWINCH to the foreground job.
func (s *Shell) Resize(cols, rows int) error {
	return pty.Setsize(s.file, winsize(cols, rows))
}

// Done is closed when the process has exited.
func (s *Shell) Done() <-chan struct{} { return s.done }

// ExitCode reports the exit status. It is valid only after Done is closed and
// is -1 when the process was killed by a signal.
func (s *Shell) ExitCode() int {
	select {
	case <-s.done:
		return s.exitCode
	default:
		return -1
	}
}

// Pid returns the process ID.
func (s *Shell) Pid() int { return s.cmd.Process.Pid }

// Close hangs up the terminal: the process group gets SIGHUP, then SIGKILL if
// it has not exited after a grace period. It is safe to call more than once.
func (s *Shell) Close() error {
	s.closeOnce.Do(func() {
		// The command is a session leader (creack/pty sets Setsid), so its PID
		// is also its process group ID.
		s.signalGroup(syscall.SIGHUP)
		select {
		case <-s.done:
		case <-time.After(killGrace):
			s.signalGroup(syscall.SIGKILL)
			<-s.done
		}
		s.closeFile()
	})
	return nil
}

func (s *Shell) signalGroup(sig syscall.Signal) {
	select {
	case <-s.done:
		return
	default:
	}
	_ = syscall.Kill(-s.cmd.Process.Pid, sig)
}

func winsize(cols, rows int) *pty.Winsize {
	return &pty.Winsize{Cols: clampDim(cols, 80), Rows: clampDim(rows, 24)}
}

// clampDim converts a dimension to the uint16 the kernel stores, substituting
// def for values that are not usable.
func clampDim(v, def int) uint16 {
	if v <= 0 {
		v = def
	}
	return uint16(min(v, 1000)) //nolint:gosec // bounded above
}
