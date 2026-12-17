package kiromon

import (
	"testing"
	"time"
)

func TestIsEnterInput(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"enter (raw mode)", "\r", true},
		{"typed text then enter", "hello\r", true},
		{"line feed (paste)", "line1\nline2", true},
		{"kitty protocol enter", "\x1b[13u", true},
		{"typed text", "hello", false},
		{"cursor position reply", "\x1b[12;1R", false},
		{"focus in", "\x1b[I", false},
		{"focus out", "\x1b[O", false},
		{"background color reply", "\x1b]11;rgb:1e1e/1e1e/1e1e\x1b\\", false},
		{"SGR mouse event", "\x1b[<35;10;5M", false},
		{"kitty protocol ctrl+c", "\x1b[99;5u", false},
		{"kitty protocol shift+enter (newline in the input box)", "\x1b[13;2u", false},
		{"ctrl+c byte", "\x03", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isEnterInput([]byte(tt.in)); got != tt.want {
				t.Errorf("isEnterInput(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// TestWrapperStartupGate runs a command that draws a startup screen and goes
// quiet, as kiro-cli does before the first prompt. Terminal replies arrive on
// stdin meanwhile. The startup must not be notified as a finished task; after
// the first Enter, a task inferred from terminal output is notified.
func TestWrapperStartupGate(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a wrapped command for several seconds")
	}
	r := startWrapped(t)

	// The TUI draws, queries the terminal, the terminal replies on stdin,
	// and the TUI keeps drawing. Output within 500 ms of stdin input is
	// skipped by echo suppression, so the last draw comes later.
	r.say("loading MCP servers...\r\n")
	r.input("\x1b[12;1R\x1b[I\x1b]11;rgb:1e1e/1e1e/1e1e\x1b\\")
	time.Sleep(600 * time.Millisecond)
	r.say("ready\r\n")

	// Quiet screen: inferred waiting, recorded but not notified.
	r.waitPTYState(StateWaiting, 3*time.Second)
	time.Sleep(time.Duration(DebounceDelay)*time.Second + time.Second)
	if got := readLines(r.notifyLog); len(got) != 0 {
		t.Fatalf("notifications during startup = %q, want none", got)
	}

	// The user submits a prompt; the program works for a while, then waits.
	r.input("do something\r")
	deadline := time.Now().Add(3 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		r.say("working " + time.Now().Format("15:04:05.000") + "\r\n")
	}
	r.waitNotified("START")
	r.waitNotified("START", "END [0-9]+秒")

	r.assertCleanedUp()
}
