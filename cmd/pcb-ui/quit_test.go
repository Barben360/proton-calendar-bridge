//go:build (linux || windows || darwin) && cgo

package main

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
)

// endedApp is an app whose loop has ended: as GLFW after Terminate, closing
// its windows (a.Quit) panics, while its driver's Quit only records the call.
type endedApp struct {
	fyne.App
	d *endedDriver
}

func (a endedApp) Quit()               { panic("a.Quit after the loop ended: GLFW is terminated") }
func (a endedApp) Driver() fyne.Driver { return a.d }

type endedDriver struct {
	fyne.Driver
	quits int
}

func (d *endedDriver) Quit() { d.quits++ }

// quitLoop runs from goroutines (the drain after a tray Quit or a signal),
// where fyne.Do runs inline once Fyne's own SIGTERM handler ended the loop:
// it must end the loop through the driver and never close the windows.
func TestQuitLoopGoesThroughTheDriver(t *testing.T) {
	test.NewApp() // fyne.Do needs a current app; the test driver runs it inline
	t.Cleanup(func() { test.NewApp() })
	d := &endedDriver{}
	quitLoop(endedApp{d: d})
	if d.quits != 1 {
		t.Fatalf("driver Quit called %d times, want 1", d.quits)
	}
}
