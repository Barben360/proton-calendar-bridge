package desktop

import (
	"os"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

// agentPath is the LaunchAgent "Start at login" writes; "" without a home
// directory.
func agentPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return launchagent.Path(home)
}

// SetAutostart writes pcb-ui's LaunchAgent, which starts exe with
// --background at each login, or deletes it.
func SetAutostart(on bool, exe string) error {
	if on {
		return launchagent.Set(agentPath(), exe)
	}
	return launchagent.Delete(agentPath())
}

// Autostart reports whether the LaunchAgent is there and starts exe (this
// executable): a stale one, after the app moved, is not "on".
func Autostart(exe string) bool { return launchagent.Starts(agentPath(), exe) }

// notificationText is s as Fyne hands it to macOS: a C string, then an
// NSString, which is nil for text that is not UTF-8. Nothing else needs a
// change: macOS shows plain text, and Fyne quotes what its AppleScript
// fallback carries.
func notificationText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", " ")
}
