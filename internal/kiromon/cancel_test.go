package kiromon

import (
	"strings"
	"testing"
	"time"
)

var trackerT0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func at(sec float64) time.Time {
	return trackerT0.Add(time.Duration(sec * float64(time.Second)))
}

func TestOutputTrackerPlaceholders(t *testing.T) {
	tests := []struct {
		name         string
		chunks       []string // fed at 1 s, 2 s, ...
		wantIdleLast bool
		wantMarkerAt float64 // seconds; 0 = never seen
	}{
		{"nothing drawn", []string{"hello\r\n"}, false, 0},
		{"idle box then a cancelled line (kiro-cli 3.10.2 after Ctrl+C)",
			[]string{"\x1b[2K› ask a question or describe a task ↵\r\n• Cancelled streaming"}, true, 1},
		{"working placeholder after the idle box",
			[]string{"› ask a question or describe a task", "\r› Kiro is working · 2s · Type to steer"}, false, 1},
		{"idle box after the working placeholder (turn end)",
			[]string{"\r› Kiro is working · 2s", "\r› ask a question or describe a task ↵"}, true, 2},
		{"marker split across chunks", []string{"\r› ask a question or de", "scribe a task ↵"}, true, 2},
		{"marker on an LF-terminated line followed by more lines",
			[]string{"› ask a question or describe a task\nfooter line\nstatus line"}, true, 1},
		{"both in one fragment, idle drawn later",
			[]string{"\r› Kiro is working\x1b[10G\x1b[2K› ask a question or describe a task"}, true, 1},
		{"both in one fragment, working drawn later",
			[]string{"\r› ask a question or describe a task\x1b[10G› Kiro is working · 1s"}, false, 0},
		{"colored and upper-case marker",
			[]string{"\r\x1b[38;5;244mAsk a question or describe a task\x1b[0m"}, true, 1},
		{"CR overwrite keeps the marker sighting",
			[]string{"\r› ask a question or describe a task\rTip: press Ctrl+G"}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var o outputTracker
			for i, c := range tt.chunks {
				o.feed([]byte(c), at(float64(i+1)))
			}
			s := o.snapshot()
			if s.IdleLast != tt.wantIdleLast {
				t.Errorf("IdleLast = %v, want %v", s.IdleLast, tt.wantIdleLast)
			}
			var wantMarker time.Time
			if tt.wantMarkerAt != 0 {
				wantMarker = at(tt.wantMarkerAt)
			}
			if !s.MarkerAt.Equal(wantMarker) {
				t.Errorf("MarkerAt = %v, want %v", s.MarkerAt, wantMarker)
			}
			if want := at(float64(len(tt.chunks))); !s.LastOutput.Equal(want) {
				t.Errorf("LastOutput = %v, want %v", s.LastOutput, want)
			}
		})
	}
}

func TestOutputTrackerEmptyChunk(t *testing.T) {
	var o outputTracker
	o.feed([]byte("x"), at(1))
	o.feed(nil, at(5))
	if s := o.snapshot(); !s.LastOutput.Equal(at(1)) {
		t.Errorf("LastOutput = %v after empty chunk, want %v", s.LastOutput, at(1))
	}
}

func TestOutputTrackerBoundsLineBuffer(t *testing.T) {
	var o outputTracker
	long := strings.Repeat("\x1b[1Cx", maxTrackedLineBytes) // no CR/LF at all
	o.feed([]byte(long), at(1))
	if len(o.lineBuf) > maxTrackedLineBytes {
		t.Fatalf("lineBuf = %d bytes, want <= %d", len(o.lineBuf), maxTrackedLineBytes)
	}
	o.feed([]byte("› ask a question or describe a task"), at(2))
	if s := o.snapshot(); !s.IdleLast || !s.MarkerAt.Equal(at(2)) {
		t.Errorf("marker after long line not seen: %+v", s)
	}
}

func TestOutputTrackerTruncationKeepsSightingTime(t *testing.T) {
	var o outputTracker
	pad := strings.Repeat("\x1b[1Cx", maxTrackedLineBytes/4) // > maxTrackedLineBytes, no CR/LF
	// The idle box is drawn at 1 s at the end of an over-long line, which
	// truncates the line buffer.
	o.feed([]byte(pad+"› ask a question or describe a task"), at(1))
	// A prompt is submitted at 3 s; at 5 s a CR arrives and nothing new is
	// drawn. The old idle box must keep its 1 s sighting time.
	o.feed([]byte("\r"), at(5))
	s := o.snapshot()
	if !s.MarkerAt.Equal(at(1)) {
		t.Errorf("MarkerAt = %v, want %v (rescanned after truncation)", s.MarkerAt, at(1))
	}
	if cancelInferred(at(3), s, at(9)) {
		t.Error("cancelInferred = true for an idle box drawn before the prompt")
	}
}

func TestCancelInferred(t *testing.T) {
	running := at(10)
	idle := outputSnapshot{LastOutput: at(12), MarkerAt: at(12), IdleLast: true}
	tests := []struct {
		name  string
		since time.Time
		snap  outputSnapshot
		now   time.Time
		want  bool
	}{
		{"idle box after the prompt, quiet for 3 s", running, idle, at(15), true},
		{"quiet for longer", running, idle, at(60), true},
		{"quiet for less than 3 s", running, idle, at(14.9), false},
		{"idle box drawn before the prompt", at(13), idle, at(30), false},
		{"working placeholder drawn last", running,
			outputSnapshot{LastOutput: at(12), MarkerAt: at(12), IdleLast: false}, at(30), false},
		{"no running time", time.Time{}, idle, at(30), false},
		{"no output yet", running, outputSnapshot{}, at(30), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cancelInferred(tt.since, tt.snap, tt.now); got != tt.want {
				t.Errorf("cancelInferred = %v, want %v", got, tt.want)
			}
		})
	}
}
