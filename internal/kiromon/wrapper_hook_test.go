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

// wrappedRun is a command running under runWrapper in standalone mode, with
// helpers to feed it kiro-cli hook events the way kiro-cli would.
type wrappedRun struct {
	t          *testing.T
	notifyLog  string
	statusPath string
	statePath  string
	env        map[string]string
	finished   chan struct{}
}

// startWrapped starts `sh -c` under runWrapper. The child dumps its PID and
// the hook environment it received, then sleeps for childSecs.
func startWrapped(t *testing.T, childSecs int) *wrappedRun {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	work := t.TempDir()

	r := &wrappedRun{t: t, notifyLog: filepath.Join(work, "notify.log"), finished: make(chan struct{})}
	notifyScript := filepath.Join(work, "notify.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + r.notifyLog + "'\n"
	if err := os.WriteFile(notifyScript, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	// Keep the wrapper away from the developer's terminal (raw mode, stdin).
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = devnull

	wrapperLog := filepath.Join(work, "wrapper.log")
	logFile, err := os.Create(wrapperLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-r.finished:
		case <-time.After(time.Duration(childSecs+10) * time.Second):
			t.Error("runWrapper did not return after the child exited")
		}
		os.Stdin = oldStdin
		devnull.Close()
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
	child := `printf '%s %s %s' "$$" "$KIROMON_WRAPPER_PID" "$KIROMON_HOOK_STATE" > "$1"; sleep ` + strconv.Itoa(childSecs)
	go func() {
		defer close(r.finished)
		runWrapper([]string{"/bin/sh", "-c", child, "sh", envOut}, cfg)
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

func (r *wrappedRun) send(event, session string) {
	r.t.Helper()
	if _, err := runHook(strings.NewReader(eventJSON(event, session)), envFunc(r.env), time.Now()); err != nil {
		r.t.Fatalf("runHook(%s, %s) error = %v", event, session, err)
	}
}

func (r *wrappedRun) waitState(want string) {
	r.t.Helper()
	waitFor(r.t, 3*time.Second, "status "+want+" via hook", func() bool {
		s, err := readStatusWithLock(r.statusPath)
		return err == nil && s.Detection == detectionHook && s.State == want
	})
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
	select {
	case <-r.finished:
	case <-time.After(15 * time.Second):
		r.t.Fatal("runWrapper did not return after the child exited")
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
// the prompt, not from the wrapper start.
func TestWrapperHookDetectionFirstPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a wrapped command for several seconds")
	}
	r := startWrapped(t, 9)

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
	r := startWrapped(t, 8)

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
