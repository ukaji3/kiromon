package kiromon

// Kiro CLI hook integration.
//
// kiro-cli (CLI V3) runs command hooks on lifecycle events. When kiro-cli runs
// under the kiromon wrapper, `kiromon -hook` records those events in a
// per-wrapper hook state file. The wrapper treats that file as the
// authoritative running/waiting state instead of inferring it from terminal
// output, which is unreliable because the kiro-cli TUI redraws only the screen
// rows that changed.
//
// Contract with kiro-cli (checked against the kiro-cli 3.10.2 runtime):
//   - The event arrives as JSON on stdin and always carries hook_event_name,
//     session_id and cwd.
//   - Exit codes have side effects: for Stop, exit 1 keeps the agent working
//     and exit 0 parses stdout as a JSON stop decision; for UserPromptSubmit,
//     exit 0 sends stdout to the model and exit 2 blocks the prompt. The hook
//     therefore always exits 0 and never writes to stdout or stderr.
//     Diagnostics go to syslog.
//   - KIRO_SESSION_ID in the hook environment is the root conversation id. It
//     equals session_id for a top-level session and differs for child
//     sessions such as subagents. Child sessions fire UserPromptSubmit but not
//     Stop (they fire SubagentStop instead), so their events are ignored.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/syslog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Environment variables exported by the wrapper to the wrapped command, and
// read by `kiromon -hook`.
const (
	envWrapperPID    = "KIROMON_WRAPPER_PID"
	envHookState     = "KIROMON_HOOK_STATE"
	envKiroSessionID = "KIRO_SESSION_ID"
)

// Kiro CLI V3 hook event names (canonical names used in hook_event_name).
const (
	hookEventSessionStart     = "SessionStart"
	hookEventUserPromptSubmit = "UserPromptSubmit"
	hookEventStop             = "Stop"
	hookEventSessionEnd       = "SessionEnd"
)

// Detection sources reported in the status file.
const (
	detectionPTY  = "pty"
	detectionHook = "hook"
)

const (
	hookStateVersion  = 1
	maxHookInputBytes = 1 << 20 // events are small; cap stdin to bound memory
	hookTimeoutSecs   = 5
	hookFilePrefix    = "hook-"
	hookFileSuffix    = ".state"
	hookLockSuffix    = ".lock"
)

// hookEvent is the subset of the kiro-cli hook event payload that kiromon uses.
type hookEvent struct {
	HookEventName string `json:"hook_event_name"`
	SessionID     string `json:"session_id"`
}

// HookSession is the hook-derived state of one top-level kiro-cli session.
type HookSession struct {
	State string    `json:"state"`
	Since time.Time `json:"since"`
}

// HookState is the content of a per-wrapper hook state file.
type HookState struct {
	Version       int                    `json:"version"`
	WrapperPID    int                    `json:"wrapper_pid"`
	Sessions      map[string]HookSession `json:"sessions"`
	LastEvent     string                 `json:"last_event"`
	IgnoredEvents int                    `json:"ignored_events"`
	UpdatedAt     time.Time              `json:"updated_at"`
}

// newHookState returns an empty hook state for the given wrapper.
func newHookState(wrapperPID int) *HookState {
	return &HookState{
		Version:    hookStateVersion,
		WrapperPID: wrapperPID,
		Sessions:   map[string]HookSession{},
	}
}

// AggregateState returns running while any tracked session is running, and
// waiting otherwise (including when no session is tracked yet).
func (hs *HookState) AggregateState() string {
	for _, s := range hs.Sessions {
		if s.State == StateRunning {
			return StateRunning
		}
	}
	return StateWaiting
}

// RunningSince returns the latest time a tracked session entered the running
// state (its last UserPromptSubmit), or the zero time when none is running.
// A change of this value marks a new prompt even if the aggregate state stays
// running, for example after a turn that ended without a Stop hook.
func (hs *HookState) RunningSince() time.Time {
	var latest time.Time
	for _, s := range hs.Sessions {
		if s.State == StateRunning && s.Since.After(latest) {
			latest = s.Since
		}
	}
	return latest
}

// hookStatePath returns the hook state file path for a wrapper process.
// The suffix is not .json so that status-file scans ignore it.
func hookStatePath(dir string, wrapperPID int) string {
	return filepath.Join(dir, fmt.Sprintf("%s%d%s", hookFilePrefix, wrapperPID, hookFileSuffix))
}

// parseHookFilePID extracts the wrapper PID from a hook state or lock file name.
func parseHookFilePID(name string) (int, bool) {
	if !strings.HasPrefix(name, hookFilePrefix) {
		return 0, false
	}
	rest := strings.TrimPrefix(name, hookFilePrefix)
	rest = strings.TrimSuffix(rest, hookLockSuffix)
	if !strings.HasSuffix(rest, hookFileSuffix) {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSuffix(rest, hookFileSuffix))
	if err != nil || pid <= 1 {
		return 0, false
	}
	return pid, true
}

// childEnv returns env with kiromon's hook variables set for the wrapped
// command. Inherited values (from an outer kiromon) are replaced.
func childEnv(env []string, wrapperPID int, statePath string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, envWrapperPID+"=") || strings.HasPrefix(kv, envHookState+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		envWrapperPID+"="+strconv.Itoa(wrapperPID),
		envHookState+"="+statePath,
	)
}

// readHookState reads a hook state file. It returns (nil, nil) when the file
// does not exist, which means the wrapped command has not reported any hook
// event.
func readHookState(path string) (*HookState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var hs HookState
	if err := json.Unmarshal(data, &hs); err != nil {
		return nil, fmt.Errorf("parse hook state %s: %w", path, err)
	}
	if hs.Version != hookStateVersion {
		return nil, fmt.Errorf("unsupported hook state version %d in %s", hs.Version, path)
	}
	if hs.Sessions == nil {
		hs.Sessions = map[string]HookSession{}
	}
	return &hs, nil
}

// applyHookEvent updates hs for one event. rootSessionID is KIRO_SESSION_ID
// from the hook environment; when set, events from other (child) sessions are
// counted and ignored. It returns a short description of what happened.
func applyHookEvent(hs *HookState, ev hookEvent, rootSessionID string, now time.Time) string {
	if ev.SessionID == "" {
		return "ignored: missing session_id"
	}
	if rootSessionID != "" && ev.SessionID != rootSessionID {
		hs.IgnoredEvents++
		hs.UpdatedAt = now
		return fmt.Sprintf("ignored: %s from child session", ev.HookEventName)
	}

	switch ev.HookEventName {
	case hookEventSessionStart:
		// A resumed session may report SessionStart again; keep its state.
		if _, ok := hs.Sessions[ev.SessionID]; !ok {
			hs.Sessions[ev.SessionID] = HookSession{State: StateWaiting, Since: now}
		}
	case hookEventUserPromptSubmit:
		hs.Sessions[ev.SessionID] = HookSession{State: StateRunning, Since: now}
	case hookEventStop:
		hs.Sessions[ev.SessionID] = HookSession{State: StateWaiting, Since: now}
	case hookEventSessionEnd:
		delete(hs.Sessions, ev.SessionID)
	default:
		return fmt.Sprintf("ignored: unsupported event %q", ev.HookEventName)
	}

	hs.LastEvent = ev.HookEventName
	hs.UpdatedAt = now
	return fmt.Sprintf("applied: %s -> %s", ev.HookEventName, hs.AggregateState())
}

// errNotUnderKiromon reports that the hook did not run under a kiromon
// wrapper. It is the normal case for kiro-cli sessions started without kiromon.
var errNotUnderKiromon = errors.New("not running under a kiromon wrapper")

// resolveHookTarget validates the wrapper PID and state file path passed in
// the environment.
func resolveHookTarget(getenv func(string) string) (string, int, error) {
	rawPID := getenv(envWrapperPID)
	if rawPID == "" {
		return "", 0, errNotUnderKiromon
	}
	pid, err := strconv.Atoi(rawPID)
	if err != nil || pid <= 1 {
		return "", 0, fmt.Errorf("invalid %s %q", envWrapperPID, rawPID)
	}
	statePath := getenv(envHookState)
	if !filepath.IsAbs(statePath) {
		return "", 0, fmt.Errorf("invalid %s %q: not an absolute path", envHookState, statePath)
	}
	if filepath.Base(statePath) != filepath.Base(hookStatePath("", pid)) {
		return "", 0, fmt.Errorf("%s %q does not match wrapper PID %d", envHookState, statePath, pid)
	}
	// Signal 0 checks that the wrapper is alive and owned by this user.
	if err := syscall.Kill(pid, 0); err != nil {
		return "", 0, fmt.Errorf("wrapper PID %d is not reachable: %w", pid, err)
	}
	return statePath, pid, nil
}

// runHook handles one hook invocation: it reads the event from stdin and
// updates the wrapper's hook state file under an exclusive lock.
func runHook(stdin io.Reader, getenv func(string) string, now time.Time) (string, error) {
	statePath, pid, err := resolveHookTarget(getenv)
	if err != nil {
		return "", err
	}

	data, err := io.ReadAll(io.LimitReader(stdin, maxHookInputBytes))
	if err != nil {
		return "", fmt.Errorf("read hook event: %w", err)
	}
	var ev hookEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return "", fmt.Errorf("parse hook event: %w", err)
	}

	// Serialize read-modify-write across concurrent hook processes.
	lock, err := os.OpenFile(statePath+hookLockSuffix, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", fmt.Errorf("open hook lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", fmt.Errorf("lock hook state: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	hs, err := readHookState(statePath)
	if err != nil {
		// A corrupt file must not wedge detection; start over from this event.
		hs = nil
	}
	if hs == nil {
		hs = newHookState(pid)
	}
	hs.WrapperPID = pid

	result := applyHookEvent(hs, ev, getenv(envKiroSessionID), now)

	out, err := json.MarshalIndent(hs, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode hook state: %w", err)
	}
	if err := atomicWriteFile(statePath, out, 0600); err != nil {
		return "", fmt.Errorf("write hook state: %w", err)
	}
	return fmt.Sprintf("PID %d: hook %s (session %s)", pid, result, ev.SessionID), nil
}

// runHookCommand implements `kiromon -hook`. It must always return 0 and
// must not write to stdout or stderr (see the contract at the top of this file).
func runHookCommand() (code int) {
	defer func() {
		if r := recover(); r != nil {
			hookLog(syslog.LOG_WARNING, fmt.Sprintf("hook panic: %v", r))
		}
		code = 0
	}()

	msg, err := runHook(os.Stdin, os.Getenv, time.Now())
	switch {
	case errors.Is(err, errNotUnderKiromon):
		// Normal for sessions not wrapped by kiromon: stay silent.
	case err != nil:
		hookLog(syslog.LOG_WARNING, "hook error: "+err.Error())
	default:
		hookLog(syslog.LOG_DEBUG, msg)
	}
	return 0
}

// hookLog writes a message to syslog, ignoring failures (syslog may be absent).
func hookLog(priority syslog.Priority, msg string) {
	w, err := syslog.New(priority|syslog.LOG_USER, "kiromon")
	if err != nil {
		return
	}
	defer w.Close()
	if priority == syslog.LOG_WARNING {
		w.Warning(msg)
		return
	}
	w.Debug(msg)
}

// kiroHooksPath returns the global kiro-cli hook file path created by -init-hooks.
func kiroHooksPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".kiro", "hooks", "kiromon.json"), nil
}

// kiroHookDef is one entry of a kiro-cli v1 hook file.
type kiroHookDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Trigger     string         `json:"trigger"`
	Action      kiroHookAction `json:"action"`
	Timeout     int            `json:"timeout"`
}

type kiroHookAction struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type kiroHookFile struct {
	Version string        `json:"version"`
	Hooks   []kiroHookDef `json:"hooks"`
}

// buildHookConfig renders the kiro-cli hook file that reports lifecycle events
// to kiromon. exe is the kiromon binary to run.
func buildHookConfig(exe string) ([]byte, error) {
	command := shellQuote(exe) + " -hook"
	desc := "Report kiro-cli state to the kiromon wrapper. Does nothing outside kiromon."
	events := []struct{ name, trigger string }{
		{"kiromon-session-start", hookEventSessionStart},
		{"kiromon-prompt-submit", hookEventUserPromptSubmit},
		{"kiromon-stop", hookEventStop},
		{"kiromon-session-end", hookEventSessionEnd},
	}
	file := kiroHookFile{Version: "v1"}
	for _, e := range events {
		file.Hooks = append(file.Hooks, kiroHookDef{
			Name:        e.name,
			Description: desc,
			Trigger:     e.trigger,
			Action:      kiroHookAction{Type: "command", Command: command},
			Timeout:     hookTimeoutSecs,
		})
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// shellQuote quotes s for POSIX sh when it contains characters outside a
// conservative safe set. kiro-cli runs hook commands through a shell.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-./+:=@%,", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// initHooksAt writes the hook file to path unless it already exists.
// It reports whether the file was created.
func initHooksAt(path, exe string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	data, err := buildHookConfig(exe)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	// O_EXCL guards against a file created after the Stat above.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return false, err
	}
	return true, nil
}

// initHooks implements `kiromon -init-hooks`.
func initHooks() int {
	path, err := kiroHooksPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving home directory: %v\n", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving kiromon executable: %v\n", err)
		return 1
	}
	created, err := initHooksAt(path, exe)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error writing hook file: %v\n", err)
		return 1
	}
	if !created {
		fmt.Printf("Hook file already exists: %s\n", path)
		return 0
	}
	fmt.Printf("Created hook file: %s\n", path)
	fmt.Printf("Hooks run: %s -hook\n", shellQuote(exe))
	return 0
}
