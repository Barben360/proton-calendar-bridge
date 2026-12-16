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
	path := filepath.Join(dir, "answers.sealed")
	writeFile(t, path, "sealed")
	find := func() doctor.Result {
		t.Helper()
		for _, c := range doctor.Checks(env, install.Host{}, nil, nil) {
			if c.Name() == "a@x: sealed answers" {
				return c.Run(t.Context())
			}
		}
		t.Fatal("no sealed answers check")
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

func TestDoctorChecksAliasesFileMode(t *testing.T) {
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
	path := filepath.Join(dir, "aliases.sealed")
	writeFile(t, path, "sealed")
	find := func() doctor.Result {
		t.Helper()
		for _, c := range doctor.Checks(env, install.Host{}, nil, nil) {
			if c.Name() == "a@x: sealed aliases" {
				return c.Run(t.Context())
			}
		}
		t.Fatal("no sealed aliases check")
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
