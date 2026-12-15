package cli_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/install"
)

const macAgent = "/home/alice/Library/LaunchAgents/io.github.barben360.pcb-ui.plist"

// macInstall is desktopInstall on macOS, where pcb-ui's autostart entry is
// its LaunchAgent. The Linux entry stays: it must be left alone there.
func macInstall(t *testing.T) *sysRig {
	t.Helper()
	s, _ := desktopInstall(t)
	s.goos = "darwin"
	s.write(macAgent, "<plist/>", 0o644)
	return s
}

// sysRig's host runs systemd: the refusal comes from the OS, not its absence.
func TestServiceCommandsRefusedOnMacOS(t *testing.T) {
	t.Parallel()
	s := macInstall(t)
	for _, args := range [][]string{
		{"install", "--json"}, {"install", "--plan", "--json"}, {"service", "start", "--json"}, {"service", "stop", "--json"},
		{"service", "restart", "--json"}, {"service", "status", "--json"}, {"service", "logs", "--json"},
	} {
		s.want(exitcode.Blocked, args...)
		if _, msg, hint := s.failure(); msg != "no service on macOS" || hint != noServiceHint {
			t.Errorf("%v: %q / %q", args, msg, hint)
		}
	}
	if ev := s.takeEvents(); len(ev) != 0 {
		t.Errorf("commands ran: %q", ev)
	}
}

func TestDoctorServiceLineOnMacOS(t *testing.T) {
	t.Parallel()
	s := macInstall(t)
	s.run("doctor", "--json") // the rig's files are placeholders: other checks fail
	var env struct {
		Data struct {
			Results []struct{ Name, Status, Message string } `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(s.stdout.Bytes(), &env); err != nil {
		t.Fatalf("no envelope (%v): %s", err, s.stdout.String())
	}
	for _, r := range env.Data.Results {
		if r.Name == "service" {
			if r.Status != "skip" || r.Message != "no service on macOS: pcb-ui's Start at login runs it" {
				t.Errorf("service line = %+v", r)
			}
			return
		}
	}
	t.Errorf("no service line in %s", s.stdout.String())
}

// pcb uninstall on macOS stops pcb-ui from starting at login and keeps the
// data: no confirmation, no logout.
func TestUninstallOnMacOSRemovesOnlyTheLaunchAgent(t *testing.T) {
	t.Parallel()
	s := macInstall(t)
	s.want(exitcode.OK, "uninstall", "--plan")
	if out := s.stdout.String(); !strings.Contains(out, "remove file "+macAgent) || !strings.Contains(out, "--delete-data") || strings.Contains(out, userStateDir) {
		t.Errorf("plan = %s", out)
	}
	if !s.exists(macAgent) {
		t.Fatal("the plan changed something")
	}
	s.want(exitcode.OK, "uninstall", "--non-interactive")
	if s.exists(macAgent) {
		t.Error("the LaunchAgent survived")
	}
	for _, kept := range []string{userConfigDir, userStateDir, autostartEntry} {
		if !s.exists(kept) {
			t.Errorf("%s was deleted", kept)
		}
	}
	if ev := s.takeEvents(); len(ev) != 0 {
		t.Errorf("ran %q, want no logout and no command", ev)
	}
	// Nothing left to remove is no failure.
	s.want(exitcode.OK, "uninstall", "--non-interactive")
	if want := "skip file " + macAgent + " — absent"; !strings.Contains(s.stdout.String(), want) {
		t.Errorf("a second uninstall lacks %q:\n%s", want, s.stdout.String())
	}
}

func TestUninstallDeleteDataOnMacOS(t *testing.T) {
	t.Parallel()
	s := macInstall(t)
	s.want(exitcode.MustAct, "uninstall", "--delete-data", "--json")
	if !s.exists(userStateDir) || !s.exists(macAgent) {
		t.Fatal("deleted without --yes")
	}
	s.want(exitcode.OK, "uninstall", "--delete-data", "--yes", "--non-interactive")
	for _, gone := range []string{userConfigDir, userStateDir, macAgent} {
		if s.exists(gone) {
			t.Errorf("%s survived", gone)
		}
	}
	if !s.exists(autostartEntry) {
		t.Error("a Linux autostart entry was deleted")
	}
}

// The LaunchAgent carries no environment: with other directories in this
// shell it is another pcb-ui's, and stays.
func TestUninstallOnMacOSKeepsTheAgentOfOtherDirectories(t *testing.T) {
	t.Parallel()
	s := macInstall(t)
	s.env["PCB_STATE_DIR"] = "/home/alice/elsewhere/pcb"
	s.want(exitcode.OK, "uninstall", "--json", "--non-interactive")
	var env struct {
		Data struct{ Steps []install.Step } `json:"data"`
	}
	if err := json.Unmarshal(s.stdout.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if st := env.Data.Steps; len(st) != 1 || st[0].Action != install.ActionKeep || !s.exists(macAgent) {
		t.Errorf("steps = %+v, agent there: %v; want it kept", st, s.exists(macAgent))
	}
}
