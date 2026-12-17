package kiromon

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// waitFor polls cond until it returns true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

// readLines returns the non-empty lines of a file (nil if it is missing).
func readLines(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// childScript is the wrapped command. It dumps its PID and the hook
// environment it received, then writes the content of $2/say to its output
// whenever that file appears, until $2/quit appears (or about 30 s pass).
const childScript = `printf '%s %s %s' "$$" "$KIROMON_WRAPPER_PID" "$KIROMON_HOOK_STATE" > "$1"
i=0
while [ ! -f "$2/quit" ] && [ "$i" -lt 600 ]; do
  if [ -f "$2/say" ]; then cat "$2/say"; rm -f "$2/say"; fi
  sleep 0.05
  i=$((i + 1))
done`

// wrappedRun is a command running under runWrapper in standalone mode, with
// helpers to feed it kiro-cli hook events the way kiro-cli would and to make
// it draw output the way the kiro-cli TUI would.
type wrappedRun struct {
	t          *testing.T
	ctl        string // control directory read by childScript
	notifyLog  string
	statusPath string
	statePath  string
	env        map[string]string
	stdinW     *os.File // the wrapper's stdin; see input
	finished   chan struct{}
}

// startWrapped starts childScript under runWrapper.
func startWrapped(t *testing.T) *wrappedRun {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	work := t.TempDir()

	r := &wrappedRun{
		t:         t,
		ctl:       filepath.Join(work, "ctl"),
		notifyLog: filepath.Join(work, "notify.log"),
		finished:  make(chan struct{}),
	}
	if err := os.Mkdir(r.ctl, 0700); err != nil {
		t.Fatal(err)
	}
	notifyScript := filepath.Join(work, "notify.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + r.notifyLog + "'\n"
	if err := os.WriteFile(notifyScript, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	// Keep the wrapper away from the developer's terminal (raw mode, stdin):
	// its stdin is a pipe that the test writes to (see input).
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.stdinW = stdinW
	oldStdin := os.Stdin
	os.Stdin = stdinR
	resetWrapperGlobals()

	wrapperLog := filepath.Join(work, "wrapper.log")
	logFile, err := os.Create(wrapperLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.quit()
		select {
		case <-r.finished:
		case <-time.After(15 * time.Second):
			t.Error("runWrapper did not return after the child was told to quit")
		}
		os.Stdin = oldStdin
		stdinW.Close() // EOF ends the wrapper's stdin copy goroutine
		stdinR.Close()
		if t.Failed() {
			b, _ := os.ReadFile(wrapperLog)
			t.Logf("wrapper log:\n%s", b)
			t.Logf("notifications: %q", readLines(r.notifyLog))
		}
	})
	cfg := &StandaloneConfig{
		Command:  notifyScript,
		StartMsg: "START",
		EndMsg:   "END {duration}",
		LogFile:  logFile,
	}

	envOut := filepath.Join(work, "env.txt")
	go func() {
		defer close(r.finished)
		runWrapper([]string{"/bin/sh", "-c", childScript, "sh", envOut, r.ctl}, cfg)
	}()

	var childPID int
	var wrapperPID string
	waitFor(t, 3*time.Second, "child environment dump", func() bool {
		b, err := os.ReadFile(envOut)
		f := strings.Fields(string(b))
		if err != nil || len(f) != 3 {
			return false
		}
		childPID, _ = strconv.Atoi(f[0])
		wrapperPID, r.statePath = f[1], f[2]
		return true
	})
	if wrapperPID != strconv.Itoa(os.Getpid()) {
		t.Fatalf("child %s = %q, want wrapper PID %d", envWrapperPID, wrapperPID, os.Getpid())
	}
	if want := hookStatePath(getStatusDir(), os.Getpid()); r.statePath != want {
		t.Fatalf("child %s = %q, want %q", envHookState, r.statePath, want)
	}
	r.statusPath = getStatusFileWithPID("sh", childPID)
	r.env = map[string]string{
		envWrapperPID:    wrapperPID,
		envHookState:     r.statePath,
		envKiroSessionID: "main",
	}

	// Let terminal-output inference report its initial state first; the
	// silent child keeps it at running.
	time.Sleep(1200 * time.Millisecond)
	return r
}

// say makes the child write s to the PTY and returns after the wrapper has
// had time to read it.
func (r *wrappedRun) say(s string) {
	r.t.Helper()
	path := filepath.Join(r.ctl, "say")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		r.t.Fatal(err)
	}
	waitFor(r.t, 3*time.Second, "child to write output", func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	})
	time.Sleep(100 * time.Millisecond)
}

// input writes s to the wrapper's stdin, as typed keys or terminal replies.
func (r *wrappedRun) input(s string) {
	r.t.Helper()
	if _, err := r.stdinW.WriteString(s); err != nil {
		r.t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
}

// waitPTYState waits for a state inferred from terminal output.
func (r *wrappedRun) waitPTYState(want string, timeout time.Duration) {
	r.t.Helper()
	waitFor(r.t, timeout, "status "+want+" via pty", func() bool {
		s, err := readStatusWithLock(r.statusPath)
		return err == nil && s.Detection == detectionPTY && s.State == want
	})
}

// quit tells the child to exit (idempotent).
func (r *wrappedRun) quit() {
	os.WriteFile(filepath.Join(r.ctl, "quit"), nil, 0600)
}

func (r *wrappedRun) send(event, session string) {
	r.t.Helper()
	if _, err := runHook(strings.NewReader(eventJSON(event, session)), envFunc(r.env), time.Now()); err != nil {
		r.t.Fatalf("runHook(%s, %s) error = %v", event, session, err)
	}
}

func (r *wrappedRun) statusIs(want string) bool {
	s, err := readStatusWithLock(r.statusPath)
	return err == nil && s.Detection == detectionHook && s.State == want
}

func (r *wrappedRun) waitStateWithin(want string, timeout time.Duration) {
	r.t.Helper()
	waitFor(r.t, timeout, "status "+want+" via hook", func() bool { return r.statusIs(want) })
}

func (r *wrappedRun) waitState(want string) {
	r.t.Helper()
	r.waitStateWithin(want, 3*time.Second)
}

// holdState checks that the status stays want for d.
func (r *wrappedRun) holdState(want string, d time.Duration) {
	r.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !r.statusIs(want) {
			s, err := readStatusWithLock(r.statusPath)
			r.t.Fatalf("status left %q within %v: %+v (err %v)", want, d, s, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitNotified waits until the notifications match the patterns exactly.
func (r *wrappedRun) waitNotified(patterns ...string) {
	r.t.Helper()
	waitFor(r.t, 3*time.Second, "notifications "+strings.Join(patterns, ", "), func() bool {
		got := readLines(r.notifyLog)
		if len(got) != len(patterns) {
			return false
		}
		for i, p := range patterns {
			if !regexp.MustCompile("^" + p + "$").MatchString(got[i]) {
				return false
			}
		}
		return true
	})
}

func (r *wrappedRun) assertCleanedUp() {
	r.t.Helper()
	r.quit()
	select {
	case <-r.finished:
	case <-time.After(15 * time.Second):
		r.t.Fatal("runWrapper did not return after the child was told to quit")
	}
	for _, p := range []string{r.statusPath, r.statePath, r.statePath + hookLockSuffix} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			r.t.Errorf("file left after exit: %s (stat err = %v)", p, err)
		}
	}
}

// TestWrapperHookDetectionFirstPrompt follows the event order observed with
// kiro-cli 3.10.2: no event until the first prompt, which brings
// UserPromptSubmit and SessionStart together. The switch to hook detection
// must notify that first task start, and {duration} must be measured from
// the prompt, not from the wrapper start. No Enter is typed: the startup
// gate applies to terminal-output inference only.
func TestWrapperHookDetectionFirstPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a wrapped command for several seconds")
	}
	r := startWrapped(t)

	r.send(hookEventUserPromptSubmit, "main")
	r.send(hookEventSessionStart, "main")
	r.waitState(StateRunning)
	r.waitNotified("START")

	// A child (subagent) session must not change the state.
	r.send(hookEventUserPromptSubmit, "subagent")
	r.send(hookEventStop, "subagent")

	time.Sleep(1200 * time.Millisecond)
	r.send(hookEventStop, "main")
	r.waitState(StateWaiting)
	// About 1-2 s passed since the prompt; the wrapper itself ran longer.
	r.waitNotified("START", "END [12]秒")

	r.send(hookEventUserPromptSubmit, "main")
	r.waitState(StateRunning)
	r.waitNotified("START", "END [12]秒", "START")
	r.send(hookEventStop, "main")
	r.waitState(StateWaiting)
	r.waitNotified("START", "END [12]秒", "START", "END [01]秒")

	r.assertCleanedUp()
}

// TestWrapperHookDetectionSilentSwitch covers a first hook state of waiting
// (SessionStart alone). Switching detection source is not a task end, so it
// must not notify, even though the inferred state was running.
func TestWrapperHookDetectionSilentSwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a wrapped command for several seconds")
	}
	r := startWrapped(t)

	r.send(hookEventSessionStart, "main")
	r.waitState(StateWaiting)
	time.Sleep(1200 * time.Millisecond)
	if got := readLines(r.notifyLog); len(got) != 0 {
		t.Fatalf("notifications after SessionStart = %q, want none", got)
	}

	r.send(hookEventUserPromptSubmit, "main")
	r.waitState(StateRunning)
	r.waitNotified("START")
	r.send(hookEventStop, "main")
	r.waitState(StateWaiting)
	r.waitNotified("START", "END [01]秒")

	r.assertCleanedUp()
}

// TestWrapperHookDetectionCancelledTurn reproduces a turn cancelled with
// Ctrl+C in kiro-cli 3.10.2: no Stop hook, the input box goes back to its idle
// placeholder, a "Cancelled streaming" line follows and the screen goes
// quiet. The turn must end about cancelIdleThreshold later, the next prompt
// must start a new task, and neither an idle box left over from before the
// prompt nor a quiet screen while working may end a turn.
func TestWrapperHookDetectionCancelledTurn(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a wrapped command for several seconds")
	}
	const (
		idleBox    = "\r\n\x1b[2K› ask a question or describe a task ↵"
		workingBox = "\r\n\x1b[2K› Kiro is working · 5s · Type to steer · Ctrl+S to queue"
		cancelled  = "\r\n• Cancelled streaming"
	)
	quiet := cancelIdleThreshold + 1500*time.Millisecond
	r := startWrapped(t)

	// The idle box is on screen before the first prompt.
	r.say(idleBox)
	r.send(hookEventUserPromptSubmit, "main")
	r.send(hookEventSessionStart, "main")
	r.waitState(StateRunning)
	r.waitNotified("START")
	r.holdState(StateRunning, quiet) // the old idle box does not end the turn

	// The idle placeholder text drawn during the turn (for example quoted in
	// the reply), then the working placeholder, then a quiet screen: still
	// working.
	r.say(idleBox + workingBox)
	r.holdState(StateRunning, quiet)
	r.waitNotified("START")

	// Ctrl+C: idle box, then the cancel line, then nothing.
	r.say(idleBox + cancelled)
	r.waitStateWithin(StateWaiting, cancelIdleThreshold+2*time.Second)
	r.waitNotified("START", "END [0-9]+秒")
	// Typing the next prompt draws output but does not start a task.
	r.say("\r\x1b[2K› next pro")
	r.holdState(StateWaiting, time.Second)
	r.waitNotified("START", "END [0-9]+秒")

	// The next prompt starts a new task although the screen still shows
	// the idle box from the cancelled turn.
	r.send(hookEventUserPromptSubmit, "main")
	r.waitState(StateRunning)
	r.waitNotified("START", "END [0-9]+秒", "START")
	r.holdState(StateRunning, quiet)

	r.say(workingBox)
	r.send(hookEventStop, "main")
	r.waitState(StateWaiting)
	r.waitNotified("START", "END [0-9]+秒", "START", "END [0-9]+秒")

	r.assertCleanedUp()
}

// resetWrapperGlobals clears the package-level wrapper state that a previous
// runWrapper in the same test binary left behind (in production runWrapper
// runs once per process).
func resetWrapperGlobals() {
	bufferMu.Lock()
	screenBuffer = nil
	bufferMu.Unlock()
	activityMu.Lock()
	lastActivity, lastOutput = time.Time{}, time.Time{}
	activityMu.Unlock()
	currentLineMu.Lock()
	currentLine = ""
	currentLineMu.Unlock()
	stdinMu.Lock()
	lastStdinInput = time.Time{}
	stdinMu.Unlock()
	promptSeenMu.Lock()
	lastPromptSeen = time.Time{}
	promptSeenMu.Unlock()
}
