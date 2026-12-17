package kiromon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// impossiblePID is above the Linux pid_max limit, so no process has it.
const impossiblePID = 2147483000

func envFunc(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// hookEnv returns a hook environment that targets a state file for this
// test process (which plays the wrapper, so the PID is alive).
func hookEnv(t *testing.T, rootSession string) (map[string]string, string) {
	t.Helper()
	statePath := hookStatePath(t.TempDir(), os.Getpid())
	env := map[string]string{
		envWrapperPID: strconv.Itoa(os.Getpid()),
		envHookState:  statePath,
	}
	if rootSession != "" {
		env[envKiroSessionID] = rootSession
	}
	return env, statePath
}

func eventJSON(name, session string) string {
	return fmt.Sprintf(`{"hook_event_name":%q,"session_id":%q,"cwd":"/tmp"}`, name, session)
}

func TestHookStateAggregate(t *testing.T) {
	hs := newHookState(100)
	if got := hs.AggregateState(); got != StateWaiting {
		t.Errorf("empty state = %q, want %q", got, StateWaiting)
	}
	hs.Sessions["a"] = HookSession{State: StateWaiting}
	hs.Sessions["b"] = HookSession{State: StateRunning}
	if got := hs.AggregateState(); got != StateRunning {
		t.Errorf("one running session = %q, want %q", got, StateRunning)
	}
	hs.Sessions["b"] = HookSession{State: StateWaiting}
	if got := hs.AggregateState(); got != StateWaiting {
		t.Errorf("all waiting = %q, want %q", got, StateWaiting)
	}
}

func TestHookStateRunningSince(t *testing.T) {
	hs := newHookState(100)
	if got := hs.RunningSince(); !got.IsZero() {
		t.Errorf("empty RunningSince = %v, want zero", got)
	}
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	hs.Sessions["a"] = HookSession{State: StateRunning, Since: t1}
	hs.Sessions["b"] = HookSession{State: StateWaiting, Since: t2.Add(time.Hour)}
	if got := hs.RunningSince(); !got.Equal(t1) {
		t.Errorf("RunningSince = %v, want %v (waiting sessions ignored)", got, t1)
	}
	hs.Sessions["c"] = HookSession{State: StateRunning, Since: t2}
	if got := hs.RunningSince(); !got.Equal(t2) {
		t.Errorf("RunningSince = %v, want latest %v", got, t2)
	}

	// A new prompt in a session that is already running moves the time.
	applyHookEvent(hs, hookEvent{hookEventUserPromptSubmit, "a"}, "", t2.Add(time.Second))
	if got := hs.RunningSince(); !got.Equal(t2.Add(time.Second)) {
		t.Errorf("RunningSince after new prompt = %v, want %v", got, t2.Add(time.Second))
	}
}

func TestApplyHookEvent(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name        string
		prior       map[string]HookSession
		event       hookEvent
		root        string
		wantState   string // aggregate state after the event
		wantSession string // state of event.SessionID, "" = absent
		wantIgnored int
	}{
		{"session start adds waiting session", nil,
			hookEvent{hookEventSessionStart, "s1"}, "s1", StateWaiting, StateWaiting, 0},
		{"prompt submit marks running", nil,
			hookEvent{hookEventUserPromptSubmit, "s1"}, "s1", StateRunning, StateRunning, 0},
		{"stop marks waiting", map[string]HookSession{"s1": {State: StateRunning}},
			hookEvent{hookEventStop, "s1"}, "s1", StateWaiting, StateWaiting, 0},
		{"session start keeps a running resumed session", map[string]HookSession{"s1": {State: StateRunning}},
			hookEvent{hookEventSessionStart, "s1"}, "s1", StateRunning, StateRunning, 0},
		{"session end removes session", map[string]HookSession{"s1": {State: StateRunning}},
			hookEvent{hookEventSessionEnd, "s1"}, "s1", StateWaiting, "", 0},
		{"child session prompt is ignored", nil,
			hookEvent{hookEventUserPromptSubmit, "child"}, "s1", StateWaiting, "", 1},
		{"no root id accepts any session", nil,
			hookEvent{hookEventUserPromptSubmit, "other"}, "", StateRunning, StateRunning, 0},
		{"unknown event is ignored", nil,
			hookEvent{"SubagentStop", "s1"}, "s1", StateWaiting, "", 0},
		{"missing session id is ignored", nil,
			hookEvent{hookEventUserPromptSubmit, ""}, "s1", StateWaiting, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHookState(100)
			for k, v := range tt.prior {
				hs.Sessions[k] = v
			}
			applyHookEvent(hs, tt.event, tt.root, now)
			if got := hs.AggregateState(); got != tt.wantState {
				t.Errorf("aggregate = %q, want %q", got, tt.wantState)
			}
			s, ok := hs.Sessions[tt.event.SessionID]
			if tt.wantSession == "" {
				if ok && tt.event.SessionID != "" {
					t.Errorf("session %q present (%q), want absent", tt.event.SessionID, s.State)
				}
			} else if !ok || s.State != tt.wantSession {
				t.Errorf("session %q = %+v (present %v), want %q", tt.event.SessionID, s, ok, tt.wantSession)
			}
			if hs.IgnoredEvents != tt.wantIgnored {
				t.Errorf("IgnoredEvents = %d, want %d", hs.IgnoredEvents, tt.wantIgnored)
			}
		})
	}
}

func TestRunHookSequence(t *testing.T) {
	env, statePath := hookEnv(t, "main")
	steps := []struct {
		event, session, want string
	}{
		{hookEventSessionStart, "main", StateWaiting},
		{hookEventUserPromptSubmit, "main", StateRunning},
		{hookEventUserPromptSubmit, "subagent", StateRunning}, // ignored
		{hookEventStop, "main", StateWaiting},
	}
	for i, s := range steps {
		if _, err := runHook(strings.NewReader(eventJSON(s.event, s.session)), envFunc(env), time.Now()); err != nil {
			t.Fatalf("step %d (%s): runHook error = %v", i, s.event, err)
		}
		hs, err := readHookState(statePath)
		if err != nil || hs == nil {
			t.Fatalf("step %d: readHookState = %v, %v", i, hs, err)
		}
		if got := hs.AggregateState(); got != s.want {
			t.Errorf("step %d (%s %s): state = %q, want %q", i, s.event, s.session, got, s.want)
		}
	}
	hs, _ := readHookState(statePath)
	if hs.IgnoredEvents != 1 || hs.WrapperPID != os.Getpid() || hs.LastEvent != hookEventStop {
		t.Errorf("final state = %+v", hs)
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("state file mode = %o, want 600", perm)
	}
}

func TestRunHookRejectsInvalidTarget(t *testing.T) {
	dir := t.TempDir()
	pid := strconv.Itoa(os.Getpid())
	tests := []struct {
		name        string
		env         map[string]string
		notUnderKmn bool
	}{
		{"not under kiromon", map[string]string{}, true},
		{"non-numeric pid", map[string]string{envWrapperPID: "abc", envHookState: hookStatePath(dir, os.Getpid())}, false},
		{"relative state path", map[string]string{envWrapperPID: pid, envHookState: "hook-" + pid + ".state"}, false},
		{"state path for another pid", map[string]string{envWrapperPID: pid, envHookState: hookStatePath(dir, 12345)}, false},
		{"dead wrapper", map[string]string{envWrapperPID: strconv.Itoa(impossiblePID), envHookState: hookStatePath(dir, impossiblePID)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runHook(strings.NewReader(eventJSON(hookEventStop, "s")), envFunc(tt.env), time.Now())
			if err == nil {
				t.Fatal("runHook succeeded, want error")
			}
			if got := err == errNotUnderKiromon; got != tt.notUnderKmn {
				t.Errorf("err = %v, errNotUnderKiromon = %v, want %v", err, got, tt.notUnderKmn)
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Errorf("files written: %d, want 0", len(entries))
			}
		})
	}
}

func TestRunHookMalformedInput(t *testing.T) {
	env, statePath := hookEnv(t, "")
	if _, err := runHook(strings.NewReader("not json"), envFunc(env), time.Now()); err == nil {
		t.Fatal("runHook succeeded on malformed input, want error")
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Errorf("state file exists after malformed input (stat err = %v)", err)
	}
}

func TestRunHookRecoversFromCorruptState(t *testing.T) {
	env, statePath := hookEnv(t, "")
	if err := os.WriteFile(statePath, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runHook(strings.NewReader(eventJSON(hookEventUserPromptSubmit, "s")), envFunc(env), time.Now()); err != nil {
		t.Fatalf("runHook error = %v", err)
	}
	hs, err := readHookState(statePath)
	if err != nil || hs.AggregateState() != StateRunning {
		t.Errorf("state after recovery = %+v, %v", hs, err)
	}
}

func TestRunHookConcurrent(t *testing.T) {
	env, statePath := hookEnv(t, "")
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ev := eventJSON(hookEventUserPromptSubmit, fmt.Sprintf("s%d", i))
			if _, err := runHook(strings.NewReader(ev), envFunc(env), time.Now()); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("runHook error = %v", err)
	}
	hs, err := readHookState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(hs.Sessions) != n {
		t.Errorf("sessions = %d, want %d (lost update)", len(hs.Sessions), n)
	}
}

func TestReadHookStateMissing(t *testing.T) {
	hs, err := readHookState(filepath.Join(t.TempDir(), "absent.state"))
	if hs != nil || err != nil {
		t.Errorf("readHookState(absent) = %v, %v; want nil, nil", hs, err)
	}
}

func TestReadHookStateVersionMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.state")
	os.WriteFile(path, []byte(`{"version":99,"sessions":{}}`), 0600)
	if _, err := readHookState(path); err == nil {
		t.Error("readHookState accepted unsupported version")
	}
}

func TestParseHookFilePID(t *testing.T) {
	tests := []struct {
		name    string
		wantPID int
		wantOK  bool
	}{
		{"hook-1234.state", 1234, true},
		{"hook-1234.state.lock", 1234, true},
		{"hook-abc.state", 0, false},
		{"hook-1.state", 0, false},
		{"kiro-cli-1234.json", 0, false},
		{"hook-1234.json", 0, false},
	}
	for _, tt := range tests {
		pid, ok := parseHookFilePID(tt.name)
		if pid != tt.wantPID || ok != tt.wantOK {
			t.Errorf("parseHookFilePID(%q) = %d, %v; want %d, %v", tt.name, pid, ok, tt.wantPID, tt.wantOK)
		}
	}
}

func TestChildEnv(t *testing.T) {
	in := []string{"PATH=/bin", envWrapperPID + "=1", envHookState + "=/old", "HOME=/h"}
	got := childEnv(in, 42, "/run/kiromon/hook-42.state")
	want := []string{"PATH=/bin", "HOME=/h", envWrapperPID + "=42", envHookState + "=/run/kiromon/hook-42.state"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("childEnv = %q, want %q", got, want)
	}
}

func TestShellQuote(t *testing.T) {
	tests := map[string]string{
		"/home/u/.local/bin/kiromon": "/home/u/.local/bin/kiromon",
		"/opt/my tools/kiromon":      "'/opt/my tools/kiromon'",
		"/tmp/it's":                  `'/tmp/it'\''s'`,
		"":                           "''",
	}
	for in, want := range tests {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildHookConfig(t *testing.T) {
	data, err := buildHookConfig("/opt/my tools/kiromon")
	if err != nil {
		t.Fatal(err)
	}
	var f kiroHookFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("generated hook file is not valid JSON: %v", err)
	}
	if f.Version != "v1" {
		t.Errorf("version = %q, want v1", f.Version)
	}
	wantTriggers := []string{hookEventSessionStart, hookEventUserPromptSubmit, hookEventStop, hookEventSessionEnd}
	if len(f.Hooks) != len(wantTriggers) {
		t.Fatalf("hooks = %d, want %d", len(f.Hooks), len(wantTriggers))
	}
	for i, h := range f.Hooks {
		if h.Trigger != wantTriggers[i] {
			t.Errorf("hook %d trigger = %q, want %q", i, h.Trigger, wantTriggers[i])
		}
		if h.Action.Type != "command" || h.Action.Command != "'/opt/my tools/kiromon' -hook" {
			t.Errorf("hook %d action = %+v", i, h.Action)
		}
		if h.Timeout != hookTimeoutSecs || h.Name == "" {
			t.Errorf("hook %d = %+v", i, h)
		}
	}
}

func TestInitHooksAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "hooks", "kiromon.json")
	created, err := initHooksAt(path, "/usr/local/bin/kiromon")
	if err != nil || !created {
		t.Fatalf("first initHooksAt = %v, %v; want true, nil", created, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("hook file mode = %o, want 600", perm)
	}

	// An existing file must not be overwritten.
	os.WriteFile(path, []byte("user edited"), 0600)
	created, err = initHooksAt(path, "/other/kiromon")
	if err != nil || created {
		t.Fatalf("second initHooksAt = %v, %v; want false, nil", created, err)
	}
	if b, _ := os.ReadFile(path); string(b) != "user edited" {
		t.Errorf("existing hook file was modified: %q", b)
	}
}

func TestCleanupStaleHookFiles(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := getStatusDir()
	alive := hookStatePath(dir, os.Getpid())
	dead := hookStatePath(dir, impossiblePID)
	for _, p := range []string{alive, alive + hookLockSuffix, dead, dead + hookLockSuffix} {
		if err := os.WriteFile(p, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	cleanupStaleFiles()

	for _, p := range []string{alive, alive + hookLockSuffix} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("live wrapper file removed: %s (%v)", p, err)
		}
	}
	for _, p := range []string{dead, dead + hookLockSuffix} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("dead wrapper file kept: %s", p)
		}
	}
}
