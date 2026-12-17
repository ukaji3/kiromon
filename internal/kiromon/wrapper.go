package kiromon

import (
	"encoding/json"
	"fmt"
	"log/syslog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

// exitCode stores the exit code to return after cleanup
var exitCode int

// Wrapper state variables
var (
	statusFile       string
	screenBuffer     []string
	bufferMu         sync.RWMutex
	lastActivity     time.Time
	lastOutput       time.Time
	activityMu       sync.RWMutex
	currentLine      string
	currentLineMu    sync.RWMutex
	lastStdinInput   time.Time
	stdinMu          sync.RWMutex
	lastPromptSeen   time.Time
	promptSeenMu     sync.RWMutex
	processStartTime time.Time
)

// runWrapper runs a command with PTY and monitors its state
func runWrapper(args []string, standalone *StandaloneConfig) {
	// Determine process name from command
	name := filepath.Base(args[0])

	// Apply preset from config if standalone is nil (bare wrapper mode)
	if standalone == nil {
		if preset := getPreset(name); preset != nil {
			if preset.Command != "" || preset.StartMsg != "" || preset.EndMsg != "" {
				standalone = &StandaloneConfig{
					Command:  preset.Command,
					StartMsg: preset.StartMsg,
					EndMsg:   preset.EndMsg,
				}
				// Apply default_command if preset has no command
				if standalone.Command == "" {
					if config := loadConfig(); config != nil && config.DefaultCommand != "" {
						standalone.Command = config.DefaultCommand
					}
				}
				// Open syslog
				if sw, err := syslog.New(syslog.LOG_INFO|syslog.LOG_USER, "kiromon"); err == nil {
					standalone.Syslog = sw
				}
			}
		}
	}

	// Create command
	cmd := exec.Command(args[0], args[1:]...)

	// Hook integration: tell the wrapped command (and the kiro-cli hooks it
	// runs) where to report lifecycle events. Remove leftovers from a previous
	// process that had the same PID.
	hookFile := hookStatePath(getStatusDir(), os.Getpid())
	os.Remove(hookFile)
	os.Remove(hookFile + hookLockSuffix)
	cmd.Env = childEnv(os.Environ(), os.Getpid(), hookFile)

	// Start with PTY
	ptmx, err := pty.Start(cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error starting command: %v\n", err)
		os.Exit(1)
	}
	defer ptmx.Close()

	// Set status file with PID for unique identification
	statusFile = getStatusFileWithPID(name, cmd.Process.Pid)

	// Handle window size
	if term.IsTerminal(int(os.Stdin.Fd())) {
		// Set initial size
		if cols, rows, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
			pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
		}

		// Handle resize
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGWINCH)
		go func() {
			for range ch {
				if cols, rows, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
					pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
				}
			}
		}()
		ch <- syscall.SIGWINCH // Initial resize
		defer signal.Stop(ch)

		// Set raw mode
		oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err == nil {
			defer term.Restore(int(os.Stdin.Fd()), oldState)
		}
	}

	// Initialize status
	lastActivity = time.Now()
	processStartTime = time.Now()
	updateStatus(StateRunning, strings.Join(args, " "), cmd.Process.Pid, "", false, detectionPTY)

	// Handle signals
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for sig := range sigCh {
			cmd.Process.Signal(sig)
		}
	}()

	// Copy stdin to pty (with activity tracking). os.Stdin is captured here so
	// the goroutine does not read the package variable after this returns.
	stdin := os.Stdin
	var enterSeen atomic.Bool // startup gate, see startup.go
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := stdin.Read(buf)
			if err != nil {
				return
			}
			if n > 0 {
				activityMu.Lock()
				lastActivity = time.Now()
				activityMu.Unlock()
				stdinMu.Lock()
				lastStdinInput = time.Now()
				stdinMu.Unlock()
				if !enterSeen.Load() && isEnterInput(buf[:n]) {
					enterSeen.Store(true)
				}
				if _, err := ptmx.Write(buf[:n]); err != nil {
					return // PTY closed
				}
			}
		}
	}()

	// Copy pty to stdout (with buffering and activity tracking)
	screen := &outputTracker{}
	go func() {
		buf := make([]byte, 4096)
		lineBuf := strings.Builder{}
		pendingCR := false

		for {
			n, err := ptmx.Read(buf)
			if err != nil {
				return
			}

			if _, err := os.Stdout.Write(buf[:n]); err != nil {
				return // stdout closed
			}

			activityMu.Lock()
			lastActivity = time.Now()
			activityMu.Unlock()

			// Cancelled-turn inference sees all output, including the
			// echo-suppression window below (see outputTracker).
			screen.feed(buf[:n], time.Now())

			// Skip currentLine update if stdin input was recent (echo suppression)
			stdinMu.RLock()
			stdinRecent := !lastStdinInput.IsZero() && time.Since(lastStdinInput) < 500*time.Millisecond
			stdinMu.RUnlock()
			if stdinRecent {
				continue
			}

			// Genuine process output (not user-input echo): mark output activity.
			// Used by the status updater to detect output-idle (waiting) state.
			activityMu.Lock()
			lastOutput = time.Now()
			activityMu.Unlock()

			// Process for line buffer (strip ANSI for storage)
			for i := 0; i < n; i++ {
				b := buf[i]
				if b == '\n' {
					line := lineBuf.String()
					if line != "" {
						addLine(line)
					}
					lineBuf.Reset()
					pendingCR = false
				} else if b == '\r' {
					// Save current line but defer reset until we see next char
					stripped := stripAnsi(lineBuf.String())
					if stripped != "" {
						currentLineMu.Lock()
						currentLine = stripped
						currentLineMu.Unlock()
						notePromptMarker(stripped)
					}
					pendingCR = true
				} else {
					if pendingCR {
						// \r not followed by \n: standalone CR, reset buffer
						lineBuf.Reset()
						pendingCR = false
					}
					lineBuf.WriteByte(b)
				}
			}

			// Always update current line after processing buffer
			if pendingCR {
				// CR was the last thing received; currentLine already set in CR handler
			} else {
				stripped := stripAnsi(lineBuf.String())
				if stripped != "" {
					currentLineMu.Lock()
					currentLine = stripped
					currentLineMu.Unlock()
					notePromptMarker(stripped)
				}
			}
		}
	}()

	// Status updater
	var lastState string
	var lastNotifiedState string
	var stateChangeTime time.Time
	var hookState string    // last aggregated hook state; "" until a hook reports
	var hookModeActive bool // standalone notifier has switched to hook detection
	var hookReadErrLogged bool
	var hookRunningSince time.Time // RunningSince of the last good hook state
	var cancelledRun time.Time     // hookRunningSince of a turn inferred as cancelled
	debounceDelay := time.Duration(DebounceDelay) * time.Second
	idleThreshold := 1 * time.Second

	updaterDone := make(chan struct{})
	updaterStopped := make(chan struct{})

	go func() {
		defer close(updaterStopped)
		ticker := time.NewTicker(time.Duration(StatusInterval) * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-updaterDone:
				return
			case <-ticker.C:
			}

			currentLineMu.RLock()
			line := currentLine
			currentLineMu.RUnlock()

			// Detect state by output activity: no process output for 1s = idle.
			// Byte-based (not currentLine string) so animated redraws (spinner,
			// streaming) count as running, and a stuck last line does not.
			now := time.Now()
			activityMu.RLock()
			lo := lastOutput
			activityMu.RUnlock()
			lineIdle := !lo.IsZero() && now.Sub(lo) >= idleThreshold

			// Certain lines indicate active processing regardless of idle time
			if lineIdle && isRunningLine(line) {
				lineIdle = false
			}

			// Genuine waiting requires the input prompt box to be currently
			// displayed: the marker must appear within the last few screen lines.
			// During processing the marker scrolls out, so idle output mid-task
			// (e.g. long thinking, or a persistent bottom hint line) is correctly
			// treated as running. Tools that never emit the marker fall back to
			// pure idle detection.
			if lineIdle {
				promptSeenMu.RLock()
				markerEverSeen := !lastPromptSeen.IsZero()
				promptSeenMu.RUnlock()
				if markerEverSeen && !promptInRecentLines(promptScanLines) {
					lineIdle = false
				}
			}

			state := StateRunning
			if lineIdle {
				state = StateWaiting
			}

			// Hook detection: once kiro-cli hooks have reported an event, the
			// hook state is authoritative and the terminal-output inference
			// above is only kept for the idle_detected diagnostic. A read error
			// keeps the last good hook state instead of falling back.
			if hs, err := readHookState(hookFile); err != nil {
				if !hookReadErrLogged {
					logToFile(standalone, "Hook state read error: %v", err)
					hookReadErrLogged = true
				}
			} else if hs != nil {
				hookState = hs.AggregateState()
				hookRunningSince = hs.RunningSince()
			}
			detection := detectionPTY
			if hookState != "" {
				state = hookState
				detection = detectionHook

				// kiro-cli runs no Stop hook for a cancelled turn. Treat the
				// turn as over once the screen shows the idle input box and
				// stays quiet; a new prompt changes hookRunningSince and makes
				// the session running again.
				if state == StateRunning {
					if !cancelledRun.IsZero() && cancelledRun.Equal(hookRunningSince) {
						state = StateWaiting
					} else if cancelInferred(hookRunningSince, screen.snapshot(), now) {
						cancelledRun = hookRunningSince
						state = StateWaiting
						logToFile(standalone, "PID %d: turn ended without a Stop hook (cancelled?): idle input box, no output for %v", cmd.Process.Pid, cancelIdleThreshold)
					}
				}
			}
			updateStatus(state, strings.Join(args, " "), cmd.Process.Pid, line, lineIdle, detection)

			// Standalone mode: check for state changes and notify with debounce
			if standalone != nil {
				debounce := debounceDelay
				if detection == detectionHook {
					// Hook events mark exact transitions, so no debounce.
					debounce = 0
					if !hookModeActive {
						// Switching detection source. kiro-cli runs SessionStart
						// together with the first prompt, so the first hook state
						// is normally running: a real task start that must be
						// notified. A first state of waiting is adopted silently,
						// because switching sources is not a task transition.
						hookModeActive = true
						if lastState == "" {
							standalone.TaskStartMu.Lock()
							standalone.TaskStartTime = now
							standalone.TaskStartMu.Unlock()
						}
						lastState = state
						stateChangeTime = now
						if state == StateWaiting {
							lastNotifiedState = state
						} else {
							// Notify on the next tick (debounce is 0 here).
							lastNotifiedState = StateWaiting
						}
						logToFile(standalone, "PID %d: switched to kiro-cli hook detection (%s)", cmd.Process.Pid, state)
						continue
					}
				}

				// Initialize lastState on first iteration
				if lastState == "" {
					lastState = state
					lastNotifiedState = state
					stateChangeTime = time.Now()
					// Initialize task start time
					standalone.TaskStartMu.Lock()
					standalone.TaskStartTime = time.Now()
					standalone.TaskStartMu.Unlock()
					stateIcon := "🔄"
					if state == StateWaiting {
						stateIcon = "⏳"
					}
					logToFile(standalone, "PID %d: %s %s (initial)", cmd.Process.Pid, stateIcon, state)
				} else if lastState != state {
					// State changed, reset debounce timer
					lastState = state
					stateChangeTime = time.Now()
				} else if lastState == state && lastNotifiedState != state {
					// State is stable, check if debounce delay has passed
					if time.Since(stateChangeTime) >= debounce {
						// Startup gate: before the first Enter, a change
						// inferred from terminal output is the program
						// starting up, not a task.
						if detection == detectionPTY && !enterSeen.Load() {
							if state == StateRunning {
								standalone.TaskStartMu.Lock()
								standalone.TaskStartTime = time.Now()
								standalone.TaskStartMu.Unlock()
							}
							stateIcon := "🔄"
							if state == StateWaiting {
								stateIcon = "⏳"
							}
							logToFile(standalone, "PID %d: %s %s (startup, not notified: no Enter yet)", cmd.Process.Pid, stateIcon, state)
							lastNotifiedState = state
							continue
						}

						var message string
						standalone.TaskStartMu.Lock()
						taskStart := standalone.TaskStartTime
						standalone.TaskStartMu.Unlock()

						if state == StateWaiting {
							// Check minimum duration before notifying
							taskDuration := time.Since(taskStart)
							if standalone.MinDuration > 0 && taskDuration < standalone.MinDuration {
								logToFile(standalone, "Skipping notification: duration %v < min %v", taskDuration, standalone.MinDuration)
								lastNotifiedState = state
								continue
							}
							message = replacePlaceholders(standalone.EndMsg, taskStart)
						} else if state == StateRunning {
							message = replacePlaceholders(standalone.StartMsg, taskStart)
							// Reset task start time for next cycle
							standalone.TaskStartMu.Lock()
							standalone.TaskStartTime = time.Now()
							standalone.TaskStartMu.Unlock()
						}

						stateIcon := "🔄"
						if state == StateWaiting {
							stateIcon = "⏳"
						}
						logToFile(standalone, "PID %d: %s %s", cmd.Process.Pid, stateIcon, state)

						if message != "" {
							logToFile(standalone, "%s", message)

							if standalone.Command != "" {
								go func(msg string, config *StandaloneConfig) {
									notifyCmd := exec.Command(config.Command, msg)
									output, err := notifyCmd.CombinedOutput()
									if err != nil {
										logToFile(config, "Command error: %v", err)
									}
									if len(output) > 0 {
										logToFile(config, "Command output: %s", strings.TrimSpace(string(output)))
									}
								}(message, standalone)
							}
						}

						lastNotifiedState = state
					}
				}
			}
		}
	}()

	// Wait for command to finish, then stop the status updater so it cannot
	// rewrite the status file after it is removed.
	err = cmd.Wait()
	close(updaterDone)
	<-updaterStopped
	updateStatus(StateStopped, strings.Join(args, " "), cmd.Process.Pid, "", false, "")

	// Cleanup: remove status and hook state files on exit
	os.Remove(statusFile)
	os.Remove(hookFile)
	os.Remove(hookFile + hookLockSuffix)

	// Close log resources if standalone mode
	if standalone != nil {
		logToFile(standalone, "Process terminated")
		if standalone.LogFile != nil {
			standalone.LogFile.Close()
		}
		if standalone.Syslog != nil {
			standalone.Syslog.Close()
		}
	}

	// Store exit code but don't call os.Exit here (let defer run first)
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
}

// addLine adds a line to the screen buffer
func addLine(line string) {
	// Strip ANSI escape sequences
	line = stripAnsi(line)
	if line == "" {
		return
	}

	notePromptMarker(line)

	bufferMu.Lock()
	defer bufferMu.Unlock()

	screenBuffer = append(screenBuffer, line)
	if len(screenBuffer) > MaxLines {
		screenBuffer = screenBuffer[len(screenBuffer)-MaxLines:]
	}
}

// notePromptMarker records the time when the input-waiting prompt marker is seen
func notePromptMarker(line string) {
	if isPromptLine(line) {
		promptSeenMu.Lock()
		lastPromptSeen = time.Now()
		promptSeenMu.Unlock()
	}
}

// promptScanLines is how many trailing screen-buffer lines are scanned for the
// input prompt marker when deciding the waiting state.
const promptScanLines = 3

// promptInRecentLines reports whether the input prompt marker appears within the
// last n lines of the screen buffer (i.e., the input box is currently displayed).
func promptInRecentLines(n int) bool {
	bufferMu.RLock()
	defer bufferMu.RUnlock()
	start := len(screenBuffer) - n
	if start < 0 {
		start = 0
	}
	for _, l := range screenBuffer[start:] {
		if isPromptLine(l) {
			return true
		}
	}
	return false
}

// updateStatus writes the current status to the status file.
// detection is detectionPTY or detectionHook ("" omits the field).
func updateStatus(state, command string, pid int, lastLine string, idleDetected bool, detection string) {
	bufferMu.RLock()
	lines := make([]string, len(screenBuffer))
	copy(lines, screenBuffer)
	bufferMu.RUnlock()

	activityMu.RLock()
	idle := time.Since(lastActivity).Seconds()
	activityMu.RUnlock()

	// Keep only last 20 lines for status
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}

	status := Status{
		State:        state,
		Command:      command,
		PID:          pid,
		StartTime:    processStartTime,
		UpdatedAt:    time.Now(),
		LastLines:    lines,
		LastLine:     lastLine,
		IdleDetected: idleDetected,
		IdleSeconds:  idle,
		Detection:    detection,
	}

	data, _ := json.MarshalIndent(status, "", "  ")
	atomicWriteFile(statusFile, data, 0600)
}
