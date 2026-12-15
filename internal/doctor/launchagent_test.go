package doctor_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/doctor"
	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

func TestLaunchAgentCheck(t *testing.T) {
	const exe = "/Users/zoë/Applications/pcb-ui.app/Contents/MacOS/pcb-ui"
	for name, c := range map[string]struct {
		plist   string // "" writes no file
		exists  bool
		status  doctor.Status
		message string
		fix     bool
	}{
		"off":            {"", true, doctor.StatusSkip, "Start at login is off", false},
		"starts the app": {string(launchagent.Plist(exe)), true, doctor.StatusOK, "starts " + exe, false},
		"app gone":       {string(launchagent.Plist(exe)), false, doctor.StatusError, exe + ", which does not exist", true},
		"no program":     {"<plist><dict/></plist>", true, doctor.StatusError, "runs no program", true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent.plist")
			if c.plist != "" {
				if err := os.WriteFile(path, []byte(c.plist), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got := doctor.LaunchAgentCheck{Path: path, Exists: func(p string) bool { return c.exists && p == exe }}.Run(t.Context())
			if got.Name != "start at login" || got.Status != c.status || !strings.Contains(got.Message, c.message) || (got.Fix != "") != c.fix {
				t.Errorf("%+v, want %s %q, a fix: %v", got, c.status, c.message, c.fix)
			}
		})
	}
	if got := (doctor.LaunchAgentCheck{}).Run(t.Context()); got.Status != doctor.StatusSkip {
		t.Errorf("no home directory: %+v, want a skip", got)
	}
}
