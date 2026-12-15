//go:build darwin && cgo

package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
)

// preflight checks for a graphical session, then for OpenGL 2.0, before any
// state is opened.
func preflight() error {
	if err := checkSession(hasWindowServer); err != nil {
		return err
	}
	return checkGL(openGL, glHint)
}

// glHint is the way out of a Mac without OpenGL 2.0: every Mac has it, a
// virtual one may not.
const glHint = "run pcb-ui on the Mac itself, not in a virtual machine without 3D acceleration; pcb serve runs without a window"

// checkSession refuses to start without a window server session (over SSH
// with nobody logged in on the screen), where AppKit would abort. Exit 10.
func checkSession(has func() bool) error {
	if has() {
		return nil
	}
	return &exitcode.Error{Code: exitcode.MustAct,
		Err:  errors.New("pcb-ui needs a graphical session (nobody is logged in on this Mac's screen)"),
		Hint: "log in on the Mac and open pcb-ui there; without a screen run pcb serve instead"}
}

// showPreflightError prints a failed preflight on stderr, and also shows it
// in an alert when pcb-ui was not started from a terminal (Finder, the Dock,
// login): nothing would be seen otherwise.
func showPreflightError(err error) {
	printError(os.Stderr, err)
	if !term.IsTerminal(int(os.Stderr.Fd())) && hasWindowServer() {
		showAlert("pcb-ui cannot start", err.Error()+"\n\n"+exitcode.HintOf(err))
	}
}

// attachConsole does nothing: a macOS binary has its terminal already.
func attachConsole() {}

// watchSessionEnd does nothing: at logout and shutdown macOS asks each app to
// quit, which watchApp handles, and launchd sends SIGTERM to the pcb-ui it
// started.
func watchSessionEnd(func()) (stop func(), err error) { return func() {}, nil }

// runOpen runs macOS's open; a test records its arguments.
var runOpen = func(args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.Command("/usr/bin/open", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("open: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// openPath opens a folder ("Open logs") in the Finder and a file ("Open
// config") in the default text editor (-t): no application is associated with
// .toml on a Mac, and a plain open then fails. openURL is not used.
func openPath(func(*url.URL) error) func(string) error {
	return func(p string) error {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return runOpen(p)
		}
		return runOpen("-t", p)
	}
}

// setWindowClass is X11's WM_CLASS: on macOS the window's app, name and icon
// come from the bundle.
func setWindowClass() {}
