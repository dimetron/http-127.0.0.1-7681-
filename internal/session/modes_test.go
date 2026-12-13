package session

import (
	"strconv"
	"testing"
)

func TestModeTrackerRestore(t *testing.T) {
	tests := []struct {
		name string
		feed []string // fed as separate writes
		want string
	}{
		{"nothing", []string{"plain text\r\n"}, ""},
		{"mouse and alt screen", []string{"\x1b[?1049h\x1b[?1000h\x1b[?1006hframe"}, "\x1b[?1000h\x1b[?1006h\x1b[?1049h"},
		{"last change wins", []string{"\x1b[?1000h\x1b[?25l\x1b[?1000l"}, "\x1b[?25l\x1b[?1000l"},
		{"several modes in one sequence", []string{"\x1b[?1002;1006h"}, "\x1b[?1002h\x1b[?1006h"},
		{"split across writes", []string{"\x1b[?10", "06", "h"}, "\x1b[?1006h"},
		{"synchronized output is not restored", []string{"\x1b[?2026h\x1b[?2004h"}, "\x1b[?2004h"},
		{"ANSI modes and SGR are ignored", []string{"\x1b[4h\x1b[1;31m\x1b[?7$p"}, ""},
		{"full reset clears", []string{"\x1b[?1000h\x1b=\x1bc"}, ""},
		{"application keypad", []string{"\x1b=\x1b[?1h"}, "\x1b[?1h\x1b="},
		{"sequences inside strings are data", []string{"\x1b]0;\x1b[?1000h title\x07"}, "\x1b[?1000h"},
		{"string ended by ST", []string{"\x1bP1$r0m\x1b\\\x1b[?1003h"}, "\x1b[?1003h"},
		{"cut inside a CSI", []string{"\x1b[?1000h\x1b[38;2;10"}, "\x1b[?1000h\x1b[38;2;10"},
		{"cut after ESC", []string{"abc\x1b"}, "\x1b"},
		{"cut inside an OSC", []string{"\x1b]8;;http://exam"}, "\x1b]"},
		{"cut inside a string terminator", []string{"\x1b]0;title\x1b"}, "\x1b]\x1b"},
		{"cancelled sequence", []string{"\x1b[?1000\x18h"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tr modeTracker
			for _, p := range tt.feed {
				tr.feed([]byte(p))
			}
			if got := string(tr.restore()); got != tt.want {
				t.Errorf("restore() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestModeTrackerBoundsItsState(t *testing.T) {
	var tr modeTracker
	for n := 1; n <= 4*maxModes; n++ {
		tr.feed([]byte("\x1b[?" + strconv.Itoa(n) + "h"))
	}
	if len(tr.modes) != maxModes {
		t.Errorf("tracked %d modes, want the cap %d", len(tr.modes), maxModes)
	}

	tr.feed([]byte("\x1b["))
	for range 10 * maxPending {
		tr.feed([]byte("1;"))
	}
	if len(tr.pending) > maxPending {
		t.Errorf("pending grew to %d bytes, want at most %d", len(tr.pending), maxPending)
	}
	// An over-long sequence must not be mistaken for a mode change.
	tr.feed([]byte("h"))
	if len(tr.modes) != maxModes {
		t.Errorf("over-long sequence changed the mode table")
	}
}
