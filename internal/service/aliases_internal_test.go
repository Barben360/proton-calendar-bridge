package service

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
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
