package kiromon

// Startup gate for terminal-output notifications.
//
// An interactive CLI cannot have finished a task before the user has
// submitted anything, but terminal-output inference sees the startup screen
// (kiro-cli loads MCP servers, prints tips, then waits) as a task that ran and
// ended, and the standalone notifier announced it as finished every time.
// No kiro-cli hook fires at launch either: kiro-cli 3.10.2 and 3.11.1 run
// SessionStart together with the first prompt. Startup takes 9 to 23 s in
// observed launches, so a fixed grace period does not work.
//
// The gate therefore opens at the first Enter key from the user. Any stdin
// input is not enough: TUIs query the terminal at startup (kiro-cli sends
// cursor position and background color queries and enables focus
// reporting), and the terminal writes the replies to stdin without the user
// typing anything. Until the gate opens, state changes inferred from
// terminal output are recorded in the status file but not notified. Hook
// detection does not use the gate, because hook events mark real prompts.

import "bytes"

// kittyEnter is the Enter key in the kitty keyboard protocol when "report
// all keys as escape codes" is on. With the "disambiguate" flag that
// kiro-cli enables, Enter still sends a plain CR.
var kittyEnter = []byte("\x1b[13u")

// isEnterInput reports whether a chunk of stdin contains an Enter key press:
// CR (raw-mode Enter), LF, or the kitty-protocol Enter escape. Terminal
// replies (cursor position, colors, focus and mouse events) contain none of
// these.
func isEnterInput(b []byte) bool {
	return bytes.IndexByte(b, '\r') >= 0 ||
		bytes.IndexByte(b, '\n') >= 0 ||
		bytes.Contains(b, kittyEnter)
}
