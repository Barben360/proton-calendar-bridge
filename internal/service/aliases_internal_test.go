package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// A reading that ends with an error is a failure, but for one that Serve's
// end cut. No login is served here, so every reading ends with one.
func TestReadAliasesErrorIsAFailureButServesEnd(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	cfg.Proton.BaseURL, cfg.Secrets.KeyFile = "http://127.0.0.1:1", filepath.Join(t.TempDir(), "key")
	now := time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)
	o := Options{Config: cfg, Now: func() time.Time { return now }}
	o.Dirs.State = t.TempDir()
	l, err := NewLocal(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if err := store.SaveState(o.Dirs.State, store.State{Phase: store.PhaseReady, Aliases: true}); err != nil {
		t.Fatal(err)
	}

	ended, end := context.WithCancel(t.Context())
	end()
	v := newLive(now, time.Minute)
	l.readAliases(ended, v)
	if v.aliasesFailing != nil {
		t.Errorf("failing since %v by Serve's end alone", v.aliasesFailing)
	}
	l.readAliases(t.Context(), v)
	if v.aliasesFailing == nil || !v.aliasesFailing.Equal(now) {
		t.Errorf("failing since %v, want %v", v.aliasesFailing, now)
	}
}

// The lock of aliases.sealed held past its timeout has a fix that says so:
// "run the command again" (mapError) means nothing in an alert.
func TestAliasFileLockHeldFix(t *testing.T) {
	t.Parallel()
	l := &Local{o: Options{Sealer: &seal.KeyFile{Path: "secrets.key"}}}
	file, ok := errors.AsType[*aliasFileError](l.aliasFileFail(fmt.Errorf("locking: %w", context.DeadlineExceeded)))
	if !ok || !strings.Contains(file.fix, "stuck pcb process") {
		t.Errorf("fix = %+v, want the stuck process named", file)
	}
}
