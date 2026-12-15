package launchagent_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

// launchd takes the agent as Set writes it and starts its program with
// --background. Only where PCB_TEST_SESSION says the session is a throwaway
// one (CI): it loads pcb-ui's own label.
func TestLaunchdRunsTheAgent(t *testing.T) {
	if os.Getenv("PCB_TEST_SESSION") == "" {
		t.Skip("loads pcb-ui's agent: set PCB_TEST_SESSION=1 on a throwaway Mac (CI does)")
	}
	dir := t.TempDir()
	out, exe := filepath.Join(dir, "args"), filepath.Join(dir, "a & b")
	script := "#!/bin/sh\necho \"$@\" > '" + out + ".new' && mv '" + out + ".new' '" + out + "'\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil { //nolint:gosec // G306: a program
		t.Fatal(err)
	}
	agent := filepath.Join(dir, launchagent.Label+".plist")
	if err := launchagent.Set(agent, exe); err != nil {
		t.Fatal(err)
	}
	domain := "gui/" + strconv.Itoa(os.Getuid())
	if b, err := exec.Command("/bin/launchctl", "bootstrap", domain, agent).CombinedOutput(); err != nil {
		t.Fatalf("launchd refused the agent: %v: %s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/launchctl", "bootout", domain+"/"+launchagent.Label).Run() })
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		b, err := os.ReadFile(out)
		if err == nil {
			if got := strings.TrimSpace(string(b)); got != "--background" {
				t.Errorf("started with %q, want --background", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("launchd did not start the program within 20 s")
		}
	}
}
