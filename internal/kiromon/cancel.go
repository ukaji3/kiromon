package kiromon

// Inferring a cancelled kiro-cli turn.
//
// kiro-cli 3.10.2 and 3.11.1 do not run the Stop hook when a turn is cancelled
// with Ctrl+C, so under hook detection the state would stay running until the
// end of the next turn. The input box placeholder tells the two states apart:
// while a turn runs it reads "Kiro is working · 2s · ..." and is redrawn every
// second; when kiro-cli waits for input it reads promptMarker
// ("ask a question or describe a task"). After a cancel, kiro-cli 3.11.1 draws
// the idle placeholder and then a "Cancelled ..." line elsewhere on the screen,
// so the idle placeholder is the last placeholder drawn but not the last text.
//
// cancelInferred combines these signals. It is evaluated only while the hook
// state is running, and only placeholders drawn after the current prompt was
// submitted count, so the idle input box left over from before the prompt
// cannot end a turn that has just started.

import (
	"strings"
	"sync"
	"time"
)

// cancelIdleThreshold is how long PTY output must stop, with the idle input
// box placeholder as the last placeholder drawn, before a running turn is
// treated as cancelled.
const cancelIdleThreshold = 3 * time.Second

// workingMarker is the input box placeholder kiro-cli shows while a turn runs.
const workingMarker = "kiro is working"

// maxTrackedLineBytes bounds the line buffer of outputTracker. TUIs move the
// cursor with escape sequences, so a "line" between CR/LF can grow long.
const maxTrackedLineBytes = 16 << 10

// outputTracker follows every byte of PTY output, including output inside
// the stdin echo-suppression window that the terminal-output inference skips.
// The TUI redraws the input box immediately after a key press such as Ctrl+C,
// so skipping that window would lose exactly the redraw that matters here.
type outputTracker struct {
	mu         sync.Mutex
	lineBuf    []byte
	scannedLen int // len(lineBuf) at the last scan; skips rescanning the same fragment
	pendingCR  bool
	seq        uint64    // counts placeholder sightings, to order them
	markerSeq  uint64    // sequence number of the last idle placeholder
	workingSeq uint64    // sequence number of the last working placeholder
	markerAt   time.Time // time of the last idle placeholder
	lastOutput time.Time // time of the last output chunk
}

// outputSnapshot is a consistent view of an outputTracker.
type outputSnapshot struct {
	LastOutput time.Time
	MarkerAt   time.Time
	// IdleLast is true when the idle placeholder was drawn after the
	// working placeholder (or the working one was never drawn).
	IdleLast bool
}

// feed processes one chunk of PTY output received at now. Each line
// fragment is scanned when it ends (CR or LF) and at chunk end; a CR not
// followed by LF starts the line over, as in the wrapper's line handling.
func (o *outputTracker) feed(b []byte, now time.Time) {
	if len(b) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lastOutput = now
	for _, c := range b {
		switch {
		case c == '\n':
			o.scan(now)
			o.resetLine()
			o.pendingCR = false
		case c == '\r':
			o.scan(now)
			o.pendingCR = true
		default:
			if o.pendingCR {
				o.resetLine()
				o.pendingCR = false
			}
			o.lineBuf = append(o.lineBuf, c)
		}
	}
	if !o.pendingCR {
		o.scan(now)
	}
	if len(o.lineBuf) > maxTrackedLineBytes {
		keep := o.lineBuf[len(o.lineBuf)-maxTrackedLineBytes/2:]
		o.lineBuf = append(o.lineBuf[:0], keep...)
		// The kept tail was scanned already: at chunk end above, or at the
		// CR when the chunk ended with one. Rescanning it at the next scan
		// point would record an old placeholder again with a later time.
		o.scannedLen = len(o.lineBuf)
	}
}

// resetLine starts a new line fragment. Caller holds mu.
func (o *outputTracker) resetLine() {
	o.lineBuf = o.lineBuf[:0]
	o.scannedLen = 0
}

// scan records which placeholder the current line fragment shows. When a
// fragment contains both, the one drawn later (further right) wins. A
// fragment that has not grown since the last scan was already recorded when
// it was drawn. Caller holds mu.
func (o *outputTracker) scan(now time.Time) {
	if len(o.lineBuf) == 0 || len(o.lineBuf) == o.scannedLen {
		return
	}
	o.scannedLen = len(o.lineBuf)
	s := strings.ToLower(stripAnsi(string(o.lineBuf)))
	im := strings.LastIndex(s, promptMarker)
	iw := strings.LastIndex(s, workingMarker)
	if im < 0 && iw < 0 {
		return
	}
	o.seq++
	if im > iw {
		o.markerSeq = o.seq
		o.markerAt = now
	} else {
		o.workingSeq = o.seq
	}
}

// snapshot returns the tracker state.
func (o *outputTracker) snapshot() outputSnapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	return outputSnapshot{
		LastOutput: o.lastOutput,
		MarkerAt:   o.markerAt,
		IdleLast:   o.markerSeq > o.workingSeq,
	}
}

// cancelInferred reports whether a turn that the hooks report as running
// since runningSince has in fact ended without a Stop hook: the idle input
// box placeholder was drawn after the prompt was submitted, no working
// placeholder was drawn after it, and no output has arrived for
// cancelIdleThreshold.
func cancelInferred(runningSince time.Time, s outputSnapshot, now time.Time) bool {
	if runningSince.IsZero() || s.LastOutput.IsZero() {
		return false
	}
	return s.IdleLast &&
		s.MarkerAt.After(runningSince) &&
		now.Sub(s.LastOutput) >= cancelIdleThreshold
}
