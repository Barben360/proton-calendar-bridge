package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

// LaunchAgentCheck checks pcb-ui's Start at login entry on macOS (its
// LaunchAgent): it must start an existing pcb-ui. A moved or deleted app
// leaves one that starts nothing, and macOS says nothing about it.
type LaunchAgentCheck struct {
	Path string // launchagent.Path; "" when the home directory is unknown
	// Exists reports whether a file exists.
	Exists func(string) bool
}

// Name implements Check.
func (LaunchAgentCheck) Name() string { return "start at login" }

// Run implements Check.
func (c LaunchAgentCheck) Run(context.Context) Result {
	r := Result{Name: c.Name()}
	b, err := os.ReadFile(c.Path)
	if c.Path == "" || errors.Is(err, fs.ErrNotExist) {
		r.Status, r.Message = StatusSkip, "Start at login is off"
		return r
	}
	if err != nil {
		r.Status, r.Message = StatusWarn, "the Start at login entry cannot be read: "+err.Error()
		return r
	}
	exe, ok := launchagent.Exe(b)
	switch {
	case !ok:
		r.Status, r.Message, r.Fix = StatusError, "Start at login runs no program: see "+c.Path, autostartFix
	case !c.Exists(exe):
		r.Status, r.Message, r.Fix = StatusError, "Start at login runs "+exe+", which does not exist", autostartFix
	default:
		r.Status, r.Message = StatusOK, "starts "+exe
	}
	return r
}
