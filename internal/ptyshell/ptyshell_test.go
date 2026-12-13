//go:build unix

package ptyshell_test

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/web-term/internal/ptyshell"
)

func start(t *testing.T, opts ptyshell.Options) *ptyshell.Shell {
	t.Helper()
	sh, err := ptyshell.Start(opts)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	return sh
}

func waitExit(t *testing.T, sh *ptyshell.Shell) {
	t.Helper()
	select {
	case <-sh.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("process did not exit")
	}
}

func TestStartRejectsEmptyCommand(t *testing.T) {
	if _, err := ptyshell.Start(ptyshell.Options{}); err == nil {
		t.Error("Start with no command succeeded")
	}
}

func TestStartReportsMissingProgram(t *testing.T) {
	if _, err := ptyshell.Start(ptyshell.Options{Command: []string{"/nonexistent/webterm-test"}}); err == nil {
		t.Error("Start with a missing program succeeded")
	}
}

func TestOutputAndExitCode(t *testing.T) {
	sh := start(t, ptyshell.Options{Command: []string{"/bin/sh", "-c", "printf hello; exit 7"}})

	out, _ := io.ReadAll(sh) // the read error at end of output is expected
	if got := string(out); got != "hello" {
		t.Errorf("output = %q, want %q", got, "hello")
	}
	waitExit(t, sh)
	if got := sh.ExitCode(); got != 7 {
		t.Errorf("ExitCode = %d, want 7", got)
	}
}

func TestIsATerminalWithRequestedSizeAndEnv(t *testing.T) {
	sh := start(t, ptyshell.Options{
		Command: []string{"/bin/sh", "-c", `test -t 0 && stty size && echo "$TERM $COLORTERM"`},
		Cols:    132,
		Rows:    43,
	})

	out, _ := io.ReadAll(sh)
	got := strings.Fields(string(out))
	want := []string{"43", "132", "xterm-256color", "truecolor"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("output fields = %q, want %q", got, want)
	}
}

func TestInputAndResize(t *testing.T) {
	// The script waits for a line, then reports the size it sees.
	sh := start(t, ptyshell.Options{Command: []string{"/bin/sh", "-c", "read line; stty size"}})

	if err := sh.Resize(100, 30); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if _, err := sh.Write([]byte("go\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	out, _ := io.ReadAll(sh)
	if !strings.Contains(string(out), "30 100") {
		t.Errorf("output = %q, want it to contain the new size %q", out, "30 100")
	}
}

func TestWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	sh := start(t, ptyshell.Options{Command: []string{"/bin/sh", "-c", "pwd -P"}, Dir: dir})

	out, _ := io.ReadAll(sh)
	// macOS reports temp dirs under /private; compare by suffix.
	if got := strings.TrimSpace(string(out)); !strings.HasSuffix(got, dir) {
		t.Errorf("pwd = %q, want it to end with %q", got, dir)
	}
}

func TestCloseTerminatesProcess(t *testing.T) {
	sh := start(t, ptyshell.Options{Command: []string{"/bin/sh", "-c", "sleep 300"}})

	closed := make(chan struct{})
	go func() {
		_ = sh.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	waitExit(t, sh)

	if err := sh.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// A process that ignores SIGHUP must still be gone when Close returns.
func TestCloseKillsProcessThatIgnoresHangup(t *testing.T) {
	sh := start(t, ptyshell.Options{Command: []string{"/bin/sh", "-c", `trap "" HUP; echo ready; while :; do sleep 1; done`}})

	buf := make([]byte, 64)
	if _, err := sh.Read(buf); err != nil { // wait until the trap is installed
		t.Fatalf("Read: %v", err)
	}

	_ = sh.Close()
	select {
	case <-sh.Done():
	default:
		t.Error("process still running after Close")
	}
	if got := sh.ExitCode(); got != -1 {
		t.Errorf("ExitCode = %d, want -1 for a signal death", got)
	}
}
