//go:build darwin && cgo

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

// "Open logs" opens the folder in the Finder; "Open config" opens the file
// in the text editor, since a Mac has no application for .toml.
func TestOpenPathPicksTheEditorForAFile(t *testing.T) {
	var got [][]string
	old := runOpen
	runOpen = func(args ...string) error { got = append(got, args); return nil }
	t.Cleanup(func() { runOpen = old })
	dir := filepath.Join(t.TempDir(), "Zoë O'Brien")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open := openPath(nil)
	for _, p := range []string{dir, file} {
		if err := open(p); err != nil {
			t.Errorf("open(%q): %v", p, err)
		}
	}
	want := [][]string{{dir}, {"-t", file}}
	if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("open ran with %q, want %q", got, want)
	}
	if err := open(filepath.Join(dir, "gone")); err == nil || len(got) != 2 {
		t.Errorf("a missing path: err %v, %d runs; want an error and no open", err, len(got)-2)
	}
}

// A failing open says why: its stderr is in the error.
func TestRunOpenReportsWhatOpenSaid(t *testing.T) {
	err := runOpen(filepath.Join(t.TempDir(), "gone"))
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("err = %v, want open's own words", err)
	}
}

func TestCheckSession(t *testing.T) {
	if err := checkSession(func() bool { return true }); err != nil {
		t.Errorf("with a session: %v", err)
	}
	err := checkSession(func() bool { return false })
	if exitcode.From(err) != exitcode.MustAct || !strings.Contains(exitcode.HintOf(err), "pcb serve") {
		t.Errorf("err = %v (exit %d, hint %q), want exit %d naming pcb serve", err, exitcode.From(err), exitcode.HintOf(err), exitcode.MustAct)
	}
}

// The switch writes the LaunchAgent of the resolved executable, under this
// test's home, and deletes it.
func TestSettingsAutostartWritesTheLaunchAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s, _ := newSettings(t)
	agent := launchagent.Path(home)
	if s.Autostart() {
		t.Fatal("autostart on in a fresh home")
	}
	if err := s.SetAutostart(true); err != nil {
		t.Fatal(err)
	}
	if !launchagent.Starts(agent, "/opt/pcb/bin/pcb-ui") || !s.Autostart() {
		t.Errorf("the agent does not start the executable; Autostart=%v", s.Autostart())
	}
	if err := s.SetAutostart(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(agent); !os.IsNotExist(err) || s.Autostart() {
		t.Errorf("after SetAutostart(false): %v, Autostart=%v", err, s.Autostart())
	}
}
