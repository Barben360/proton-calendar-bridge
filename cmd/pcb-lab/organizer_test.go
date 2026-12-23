package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/labtest"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

// organizerEnv is a lab session with the credentials and both guests set.
func organizerEnv(t *testing.T) (f *labtest.Front, cal, dir string) {
	t.Helper()
	f = labtest.NewFront(t, &labtest.Front{})
	cal = f.Backend.AddCalendar(labtest.User, protontest.Calendar{Name: "Personal"})
	dir = labEnv(t, f, "")
	t.Setenv("PCB_LAB_USERNAME", labtest.User)
	t.Setenv("PCB_LAB_PASSWORD", labtest.Pass)
	t.Setenv("PCB_E20_PROTON_ORGANIZER", "paula-proton@example.test")
	t.Setenv("PCB_E20_EXTERNAL_ORGANIZER", "erin-external@example.test")
	return f, cal, dir
}

// A bad invocation, a missing --yes among them, makes no request.
func TestOrganizerCommandsRefuse(t *testing.T) {
	f, cal, dir := organizerEnv(t)
	f.Mu.Lock()
	before := f.Requests
	f.Mu.Unlock()
	const start = "2099-01-05T09:00:00Z"
	for _, args := range [][]string{
		{"organizer-invite", "--state-dir", dir, "--calendar", cal, "--title", "pcb-e24 a", "--start", start},
		{"organizer-invite", "--state-dir", dir, "--calendar", cal, "--title", "Kick-off", "--start", start, "--yes"},
		{"organizer-invite", "--state-dir", dir, "--calendar", cal, "--title", "pcb-e24 a", "--start", "tomorrow", "--yes"},
		{"organizer-invite", "--state-dir", dir, "--calendar", cal, "--title", "pcb-e24 a", "--start", start, "--guests", "boss", "--yes"},
		{"organizer-invite", "--calendar", cal, "--title", "pcb-e24 a", "--start", start, "--yes"},
		{"organizer-cancel", "--state-dir", dir, "--calendar", cal, "--event", "e", "--uid-hash", "h"},
		{"organizer-cancel", "--state-dir", dir, "--calendar", cal, "--event", "e", "--yes"},
		{"organizer-lookups", "--state-dir", dir, "--from", start, "--to", start},
	} {
		if code, env := run(t, append([]string{"probe"}, args...)...); code != exitcode.Usage || env["ok"] != false {
			t.Errorf("%v: code %d, envelope %v; want Usage", args, code, env)
		}
	}
	t.Setenv("PCB_E20_EXTERNAL_ORGANIZER", "")
	if code, _ := run(t, "probe", "organizer-invite", "--state-dir", dir, "--calendar", cal, "--title", "pcb-e24 a", "--start", start, "--yes"); code != exitcode.Usage {
		t.Errorf("without the external guest's address: code %d, want Usage", code)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Requests != before {
		t.Errorf("%d request(s) made by refused invocations", f.Requests-before)
	}
}

// Invite then cancel, by the ID and hash the first prints; no output holds
// a guest's address.
func TestOrganizerInviteThenCancel(t *testing.T) {
	f, cal, dir := organizerEnv(t)
	code, env := run(t, "probe", "organizer-invite", "--state-dir", dir, "--calendar", cal, "--title", "pcb-e24 a",
		"--start", "2099-01-05T09:00:00Z", "--yes")
	if code != exitcode.OK || env["ok"] != true {
		t.Fatalf("code %d, envelope %v", code, env)
	}
	if out := fmt.Sprint(env); strings.Contains(out, "example.test") {
		t.Errorf("the output holds a guest's address: %s", out)
	}
	row := env["data"].(map[string]any)["row"].(map[string]any)
	code, env = run(t, "probe", "organizer-cancel", "--state-dir", dir, "--calendar", cal, "--event", row["id"].(string),
		"--uid-hash", row["uid_hash"].(string), "--yes")
	if code != exitcode.OK || env["data"].(map[string]any)["delete"].(map[string]any)["code"] != float64(1000) {
		t.Fatalf("cancel: code %d, envelope %v", code, env)
	}
	if sent := f.Backend.SentMail(); len(sent) != 2 || !strings.HasPrefix(sent[0].Subject, "Invitation: ") || !strings.HasPrefix(sent[1].Subject, "Cancelled: ") {
		t.Errorf("sent = %+v, want the invitation then the cancellation", sent)
	}
}
