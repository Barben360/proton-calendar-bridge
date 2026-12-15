package launchagent_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

const exe = "/Users/alice/Applications/pcb-ui.app/Contents/MacOS/pcb-ui"

func TestPath(t *testing.T) {
	home := t.TempDir()
	if got, want := launchagent.Path(home), filepath.Join(home, "Library", "LaunchAgents", "io.github.barben360.pcb-ui.plist"); got != want {
		t.Errorf("Path = %q, want %q", got, want)
	}
	for _, home := range []string{"", "relative"} {
		if got := launchagent.Path(home); got != "" {
			t.Errorf("Path(%q) = %q, want none", home, got)
		}
	}
}

// What launchd reads: the program with --background, once per graphical
// login, and no KeepAlive, which would bring back a pcb-ui the user quit.
func TestPlist(t *testing.T) {
	flat := strings.Join(strings.Fields(string(launchagent.Plist(exe))), "")
	for _, want := range []string{
		"<key>Label</key><string>io.github.barben360.pcb-ui</string>",
		"<key>ProgramArguments</key><array><string>" + exe + "</string><string>--background</string></array>",
		"<key>RunAtLoad</key><true/>",
		"<key>LimitLoadToSessionType</key><string>Aqua</string>",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("the agent lacks %s:\n%s", want, flat)
		}
	}
	if strings.Contains(flat, "KeepAlive") {
		t.Error("KeepAlive would restart a pcb-ui the user quit")
	}
}

// What Set writes, Starts reads back, whatever the path holds; and launchd's
// own reader takes it, on a Mac.
func TestSetThenStarts(t *testing.T) {
	for _, exe := range []string{exe, "/Users/zoë/My Apps/pcb-ui", `/a/<b> & "c" 'd'/pcb-ui`} {
		if !filepath.IsAbs(exe) {
			t.Skip("macOS paths are not absolute on Windows")
		}
		path := launchagent.Path(t.TempDir())
		if launchagent.Starts(path, exe) {
			t.Fatal("on before it was set")
		}
		if err := launchagent.Set(path, exe); err != nil {
			t.Fatal(err)
		}
		if !launchagent.Starts(path, exe) {
			t.Errorf("Starts(%q) is false right after Set", exe)
		}
		if launchagent.Starts(path, exe+"x") {
			t.Errorf("Starts is true for %qx: a stale agent shows on", exe)
		}
		if plutil, err := exec.LookPath("plutil"); err == nil {
			out, err := exec.Command(plutil, "-extract", "ProgramArguments.0", "raw", path).CombinedOutput()
			if got := strings.TrimSuffix(string(out), "\n"); err != nil || got != exe {
				t.Errorf("plutil reads the program as %q (%v), want %q", got, err, exe)
			}
		}
		if err := launchagent.Delete(path); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the agent is still there: %v", err)
		}
		if err := launchagent.Delete(path); err != nil {
			t.Errorf("Delete twice: %v", err)
		}
	}
}

func TestSetRefuses(t *testing.T) {
	path := launchagent.Path(t.TempDir())
	for name, c := range map[string]struct{ path, exe, want string }{
		"no home":       {"", exe, "HOME"},
		"relative path": {path, "pcb-ui", "absolute path"},
		"translocated":  {path, "/private/var/folders/x/T/AppTranslocation/0A-1B/d/pcb-ui.app/Contents/MacOS/pcb-ui", "Applications folder"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "translocated" && !filepath.IsAbs(c.exe) {
				t.Skip("macOS paths are not absolute on Windows")
			}
			if err := launchagent.Set(c.path, c.exe); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Set: %v, want an error naming %q", err, c.want)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("a refused Set wrote the agent: %v", err)
			}
		})
	}
}

func TestExeOfWhatIsNotOurAgent(t *testing.T) {
	for name, plist := range map[string]string{
		"not XML":            "bplist00\x01\x02",
		"empty":              "",
		"no arguments":       "<plist><dict><key>Label</key><string>x</string></dict></plist>",
		"an empty array":     "<plist><dict><key>ProgramArguments</key><array></array><key>Label</key><string>x</string></dict></plist>",
		"an empty program":   "<plist><dict><key>ProgramArguments</key><array><string></string></array></dict></plist>",
		"cut in the program": "<plist><dict><key>ProgramArguments</key><array><string>/a/pcb",
	} {
		if got, ok := launchagent.Exe([]byte(plist)); ok {
			t.Errorf("%s: Exe = %q, want none", name, got)
		}
	}
}
