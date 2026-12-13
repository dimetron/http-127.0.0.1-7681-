package session

import (
	"bytes"
	"slices"
	"strconv"
)

// modeTracker follows the terminal modes set by output that has fallen out of
// the replay buffer.
//
// A full-screen program enables mouse reporting, the alternate screen,
// bracketed paste and the like once, when it starts. When that part of the
// output is trimmed, replaying only the tail leaves a reattaching terminal in
// its default modes: the screen repaints, but clicks are no longer reported to
// the program. The tracker is fed every trimmed byte, so its state is the
// terminal's state at the start of the retained buffer, and [modeTracker.restore]
// renders it as a prefix to send ahead of the replay.
type modeTracker struct {
	state   parseState
	pending []byte // the unfinished sequence, as far as it is worth replaying

	modes  map[int]bool // DEC private modes: CSI ? n h / CSI ? n l
	keypad bool         // application keypad: ESC = / ESC >
}

type parseState uint8

const (
	stGround    parseState = iota
	stEscape               // after ESC
	stCSI                  // after ESC [
	stString               // inside an OSC, DCS, APC, PM or SOS string
	stStringEsc            // ESC seen inside a string; a following \ ends it
)

const (
	esc = 0x1b
	bel = 0x07
	can = 0x18
	sub = 0x1a

	// maxPending bounds the kept prefix of an unfinished control sequence;
	// real ones are a few dozen bytes.
	maxPending = 256
	// maxModes bounds the table against output that sets arbitrary numbers.
	maxModes = 256

	// modeSyncOutput is synchronized output. It brackets a single frame, so it
	// is never worth restoring, and restoring "set" would stall rendering.
	modeSyncOutput = 2026
)

// feed advances the tracker over p.
func (t *modeTracker) feed(p []byte) {
	for len(p) > 0 {
		if t.state == stGround {
			i := bytes.IndexByte(p, esc)
			if i < 0 {
				return
			}
			p = p[i:]
		}
		t.step(p[0])
		p = p[1:]
	}
}

func (t *modeTracker) step(b byte) {
	switch t.state {
	case stGround:
		if b == esc {
			t.begin()
		}

	case stEscape:
		switch {
		case b == esc:
			t.begin()
		case b == can || b == sub:
			t.end()
		case b == '[':
			t.state = stCSI
			t.keep(b)
		case b == ']' || b == 'P' || b == '_' || b == '^' || b == 'X':
			t.state = stString
			t.keep(b)
		case b >= 0x20 && b <= 0x2f: // intermediate, e.g. ESC ( B
			t.keep(b)
		case b < 0x20: // a C0 control executes without ending the sequence
		default:
			if len(t.pending) == 1 { // no intermediates
				switch b {
				case 'c': // RIS: full reset
					t.modes = nil
					t.keypad = false
				case '=':
					t.keypad = true
				case '>':
					t.keypad = false
				}
			}
			t.end()
		}

	case stCSI:
		switch {
		case b == esc:
			t.begin()
		case b == can || b == sub:
			t.end()
		case b >= 0x40 && b <= 0x7e:
			t.dispatchCSI(b)
			t.end()
		case b >= 0x20:
			t.keep(b)
		}

	case stString:
		switch b {
		case esc:
			t.state = stStringEsc
		case bel, can, sub:
			t.end()
		}

	case stStringEsc:
		switch b {
		case '\\':
			t.end()
		case esc:
		default:
			// Not a terminator after all: the ESC began a new sequence.
			t.begin()
			t.step(b)
		}
	}
}

func (t *modeTracker) begin() {
	t.state = stEscape
	t.pending = append(t.pending[:0], esc)
}

func (t *modeTracker) end() {
	t.state = stGround
	t.pending = t.pending[:0]
}

func (t *modeTracker) keep(b byte) {
	if len(t.pending) < maxPending {
		t.pending = append(t.pending, b)
	}
}

// dispatchCSI records a completed DEC private mode change; every other
// control sequence is ignored.
func (t *modeTracker) dispatchCSI(final byte) {
	if final != 'h' && final != 'l' {
		return
	}
	params := t.pending[2:] // after ESC [
	if len(t.pending) >= maxPending || len(params) < 2 || params[0] != '?' {
		return
	}
	for field := range bytes.SplitSeq(params[1:], []byte{';'}) {
		n, err := strconv.Atoi(string(field))
		if err != nil || n <= 0 || n > 65535 || n == modeSyncOutput {
			continue // also rejects sequences with intermediates
		}
		if _, known := t.modes[n]; !known && len(t.modes) >= maxModes {
			continue
		}
		if t.modes == nil {
			t.modes = make(map[int]bool)
		}
		t.modes[n] = final == 'h'
	}
}

// restore returns bytes that bring a freshly reset terminal to the tracked
// state. It ends with the start of any sequence the buffer boundary cut in
// two, so that the retained output continues it instead of printing its
// remainder as text. It returns nil when there is nothing to restore.
func (t *modeTracker) restore() []byte {
	var out []byte
	nums := make([]int, 0, len(t.modes))
	for n := range t.modes {
		nums = append(nums, n)
	}
	slices.Sort(nums)
	for _, n := range nums {
		out = append(out, esc, '[', '?')
		out = strconv.AppendInt(out, int64(n), 10)
		if t.modes[n] {
			out = append(out, 'h')
		} else {
			out = append(out, 'l')
		}
	}
	if t.keypad {
		out = append(out, esc, '=')
	}

	switch t.state {
	case stGround:
	case stString, stStringEsc:
		// Reopen the string with its introducer alone: the terminal swallows
		// the remaining payload up to the terminator.
		out = append(out, t.pending[:2]...)
		if t.state == stStringEsc {
			out = append(out, esc)
		}
	default:
		out = append(out, t.pending...)
	}
	return out
}
