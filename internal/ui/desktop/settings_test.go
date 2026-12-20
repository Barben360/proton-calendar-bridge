package desktop

import (
	"errors"
	"slices"
	"testing"

	"fyne.io/fyne/v2/test"
)

func TestSettingsLegacyMCPSwitch(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("")
	f.tap("Settings")
	sw := f.toggle("Legacy MCP clients")
	if sw.On {
		t.Fatal("switch on by default")
	}
	test.Tap(sw)
	f.wait()
	if !f.set.legacyMCP || !sw.On || !slices.Equal(f.set.calls, []string{"legacymcp"}) {
		t.Errorf("calls %v, kept %v, shown %v", f.set.calls, f.set.legacyMCP, sw.On)
	}
	// A change that cannot be saved shows what is still in force.
	f.set.legacyErr = errors.New("disk full")
	test.Tap(sw)
	f.wait()
	if !sw.On {
		t.Error("the switch shows off, yet legacy MCP is still on")
	}
}
