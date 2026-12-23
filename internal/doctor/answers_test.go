package doctor_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/doctor"
	"github.com/Barben360/proton-calendar-bridge/internal/install"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

func TestDoctorChecksAnswersFileMode(t *testing.T) {
	checkSealedMode(t, "answers.sealed", "sealed answers")
}

func TestDoctorChecksAliasesFileMode(t *testing.T) {
	checkSealedMode(t, "aliases.sealed", "sealed aliases")
}

func TestDoctorChecksInvitesFileMode(t *testing.T) {
	checkSealedMode(t, "invites.sealed", "sealed invitations")
}

// checkSealedMode: doctor's check label accepts file at 0600 and, wider,
// says how to mend it.
func checkSealedMode(t *testing.T, file, label string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes: the access-list twin is TestModeChecksJudgeTheOwnerOfDirectoriesOnly")
	}
	root := t.TempDir()
	state := filepath.Join(root, "state")
	env := func(k string) string {
		return map[string]string{"PCB_STATE_DIR": state, "PCB_CONFIG_DIR": filepath.Join(root, "config")}[k]
	}
	writeFile(t, filepath.Join(state, "layout.json"), `{"version": 2}`)
	dir := store.AccountDir(state, "aaaaaaaa")
	saveState(t, dir, "a@x")
	path := filepath.Join(dir, file)
	writeFile(t, path, "sealed")
	find := func() doctor.Result {
		t.Helper()
		for _, c := range doctor.Checks(env, install.Host{}, nil, nil) {
			if c.Name() == "a@x: "+label {
				return c.Run(t.Context())
			}
		}
		t.Fatalf("no %s check", label)
		return doctor.Result{}
	}
	if r := find(); r.Status != doctor.StatusOK {
		t.Fatalf("0600: %+v", r)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := find(); r.Status != doctor.StatusError || r.Fix != "chmod 600 "+path {
		t.Errorf("0644: %+v", r)
	}
}
