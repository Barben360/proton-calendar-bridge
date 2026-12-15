//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa

#include <stdbool.h>
#include <stdlib.h>

bool pcbHasWindowServer(void);
void pcbShowAlert(const char *title, const char *text);
void pcbWatchApp(void);
*/
import "C"

import "unsafe"

// appShow and appQuit are what watchApp was given; the Apple events call them
// on the main thread.
var appShow, appQuit func()

// watchApp makes pcb-ui answer what macOS asks of a running app, which GLFW
// does not do for an app that lives in the menu bar:
//
//   - reopen: macOS never starts a second copy of an app. Opening pcb-ui
//     again (the Finder, the Dock, Spotlight) sends this event to the first,
//     which would do nothing with its window hidden. show shows it.
//   - quit (the Dock's Quit, a logout, a restart): GLFW closes the windows
//     and answers "cancelled", and a cancelled quit stops the logout. quit
//     drains the bridge and ends the app; macOS waits for that.
//
// It must run on the main thread, after Fyne initialised GLFW (its first
// NewWindow does): AppKit installs its own handlers then.
func watchApp(show, quit func()) {
	appShow, appQuit = show, quit
	C.pcbWatchApp()
}

//export pcbAppReopened
func pcbAppReopened() { appShow() }

//export pcbAppQuit
func pcbAppQuit() { appQuit() }

// hasWindowServer reports whether this process is in a graphical session.
func hasWindowServer() bool { return bool(C.pcbHasWindowServer()) }

// showAlert shows a system alert with an OK button and waits for it.
func showAlert(title, text string) {
	t, b := C.CString(title), C.CString(text)
	defer C.free(unsafe.Pointer(t))
	defer C.free(unsafe.Pointer(b))
	C.pcbShowAlert(t, b)
}
