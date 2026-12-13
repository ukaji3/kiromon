package kiromon

import (
	"os"
	"path/filepath"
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

func readLines(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

// TestWrapperHookDetection runs a real command under runWrapper in standalone
// mode and feeds it kiro-cli hook events through runHook, as kiro-cli would.
// It checks the environment handed to the child, the switch to hook detection
// without a spurious notification, child-session filtering, the start/end
// notifications, and cleanup of the status and hook files.
func TestWrapperHookDetection(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a wrapped command for several seconds")
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	work := t.TempDir()

	notifyLog := filepath.Join(work, "notify.log")
	notifyScript := filepath.Join(work, "notify.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + notifyLog + "'\n"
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
	t.Cleanup(func() {
		os.Stdin = oldStdin
		devnull.Close()
	})

	wrapperLog := filepath.Join(work, "wrapper.log")
	logFile, err := os.Create(wrapperLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(wrapperLog)
			t.Logf("wrapper log:\n%s", b)
			t.Logf("notifications: %q", readLines(notifyLog))
		}
	})
	cfg := &StandaloneConfig{
		Command:  notifyScript,
		StartMsg: "START",
		EndMsg:   "END",
		LogFile:  logFile,
	}

	envOut := filepath.Join(work, "env.txt")
	child := `printf '%s %s %s' "$$" "$KIROMON_WRAPPER_PID" "$KIROMON_HOOK_STATE" > "$1"; sleep 8`
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runWrapper([]string{"/bin/sh", "-c", child, "sh", envOut}, cfg)
	}()

	var childPID int
	var wrapperPID, statePath string
	waitFor(t, 3*time.Second, "child environment dump", func() bool {
		f := readLines(envOut)
		if len(f) != 3 {
			return false
		}
		childPID, _ = strconv.Atoi(f[0])
		wrapperPID, statePath = f[1], f[2]
		return true
	})
	if wrapperPID != strconv.Itoa(os.Getpid()) {
		t.Fatalf("child %s = %q, want wrapper PID %d", envWrapperPID, wrapperPID, os.Getpid())
	}
	if want := hookStatePath(getStatusDir(), os.Getpid()); statePath != want {
		t.Fatalf("child %s = %q, want %q", envHookState, statePath, want)
	}

	statusPath := getStatusFileWithPID("sh", childPID)
	env := map[string]string{
		envWrapperPID:    wrapperPID,
		envHookState:     statePath,
		envKiroSessionID: "main",
	}
	send := func(event, session string) {
		t.Helper()
		if _, err := runHook(strings.NewReader(eventJSON(event, session)), envFunc(env), time.Now()); err != nil {
			t.Fatalf("runHook(%s, %s) error = %v", event, session, err)
		}
	}
	waitState := func(want string) {
		t.Helper()
		waitFor(t, 3*time.Second, "status "+want+" via hook", func() bool {
			s, err := readStatusWithLock(statusPath)
			return err == nil && s.Detection == detectionHook && s.State == want
		})
	}
	waitNotified := func(want []string) {
		t.Helper()
		waitFor(t, 3*time.Second, "notifications "+strings.Join(want, ","), func() bool {
			return strings.Join(readLines(notifyLog), ",") == strings.Join(want, ",")
		})
	}

	// Let terminal-output inference report its initial state first; the
	// silent child keeps it at running.
	time.Sleep(1200 * time.Millisecond)

	// SessionStart switches to hook detection without a notification, even
	// though the state moves from running (inferred) to waiting (hook).
	send(hookEventSessionStart, "main")
	waitState(StateWaiting)

	// A child (subagent) session must not start a task.
	send(hookEventUserPromptSubmit, "subagent")
	time.Sleep(1200 * time.Millisecond)
	if got := readLines(notifyLog); len(got) != 0 {
		t.Fatalf("notifications before any prompt = %q, want none", got)
	}

	send(hookEventUserPromptSubmit, "main")
	waitState(StateRunning)
	waitNotified([]string{"START"})

	send(hookEventStop, "main")
	waitState(StateWaiting)
	waitNotified([]string{"START", "END"})

	select {
	case <-finished:
	case <-time.After(15 * time.Second):
		t.Fatal("runWrapper did not return after the child exited")
	}

	for _, p := range []string{statusPath, statePath, statePath + hookLockSuffix} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("file left after exit: %s (stat err = %v)", p, err)
		}
	}
}
