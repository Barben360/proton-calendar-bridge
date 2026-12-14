package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/labtest"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

func hashOf(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:])[:12]
}

// rowIDs are the IDs invitation-rows lists for cal.
func rowIDs(t *testing.T, dir, cal string) map[string]bool {
	t.Helper()
	code, env := run(t, "probe", "invitation-rows", "--state-dir", dir, "--calendar", cal, "--since", "2000-01-01T00:00:00Z")
	if code != exitcode.OK {
		t.Fatalf("invitation-rows: code %d, %v", code, env)
	}
	ids := map[string]bool{}
	for _, r := range env["data"].([]any) {
		ids[r.(map[string]any)["id"].(string)] = true
	}
	return ids
}

// delete-event deletes only the row whose UID matches --uid-hash, and only
// with --yes.
func TestProbeDeleteEventDeletesOnlyTheCheckedRow(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	cal := f.Backend.AddCalendar(labtest.User, protontest.Calendar{Name: "Personal"})
	dir := labEnv(t, f, "")
	a := f.Backend.AddEvent(cal, protontest.Event{UID: "leftover@example.test", Start: 1797000000, End: 1797003600})
	b := f.Backend.AddEvent(cal, protontest.Event{UID: "keep@example.test", Start: 1797000000, End: 1797003600})

	if code, env := run(t, "probe", "delete-event", "--state-dir", dir, "--calendar", cal, "--event", a,
		"--uid-hash", hashOf("leftover@example.test")); code != exitcode.Usage {
		t.Fatalf("without --yes: code %d, %v; want a usage error", code, env)
	}
	if code, env := run(t, "probe", "delete-event", "--state-dir", dir, "--calendar", cal, "--event", a,
		"--uid-hash", hashOf("keep@example.test"), "--yes"); code != exitcode.Usage {
		t.Fatalf("a hash of another row: code %d, %v; want a usage error", code, env)
	}
	if ids := rowIDs(t, dir, cal); !ids[a] || !ids[b] {
		t.Fatalf("rows after the refused deletes = %v: want both", ids)
	}

	code, env := run(t, "probe", "delete-event", "--state-dir", dir, "--calendar", cal, "--event", a,
		"--uid-hash", hashOf("leftover@example.test"), "--yes")
	if code != exitcode.OK || env["data"].(map[string]any)["code"] != float64(1000) {
		t.Fatalf("delete: code %d, %v; want code 1000", code, env)
	}
	if ids := rowIDs(t, dir, cal); ids[a] || !ids[b] {
		t.Errorf("rows after the delete = %v: want only %s", ids, b)
	}
}

// logout revokes the saved session on Proton, deletes session.json, and
// leaves the account's other sessions alone.
func TestLogoutRevokesOnlyTheSavedSession(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "")
	other := otherSession(t, f)
	copyDir := t.TempDir()
	b, err := os.ReadFile(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, "session.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	code, env := run(t, "logout", "--state-dir", dir)
	if code != exitcode.OK || env["data"].(map[string]any)["revoked"] != true {
		t.Fatalf("logout: code %d, %v", code, env)
	}
	if _, err := os.Stat(filepath.Join(dir, "session.json")); !os.IsNotExist(err) {
		t.Errorf("session.json after logout: %v, want it gone", err)
	}
	if s, err := session.Resume(t.Context(), session.Options{BaseURL: f.URL, StateDir: copyDir}); err == nil {
		s.Close()
		t.Error("a copy of the saved tokens still works: the session was not revoked on Proton")
	}
	s, err := session.Resume(t.Context(), other)
	if err != nil {
		t.Fatalf("the other session was revoked too: %v", err)
	}
	s.Close()
	if code, _ := run(t, "logout", "--state-dir", dir); code == exitcode.OK {
		t.Error("a second logout with no saved session succeeded")
	}
}
