package access_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/access"
	"github.com/Barben360/proton-calendar-bridge/internal/acl/acltest"
)

func TestLegacyMCPSwitch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state") // made by the switch
	if access.LegacyMCP(dir) {
		t.Fatal("on with no state directory, want off")
	}
	for _, on := range []bool{true, true, false} {
		if err := access.SetLegacyMCP(dir, on); err != nil {
			t.Fatal(err)
		}
		if got := access.LegacyMCP(dir); got != on {
			t.Errorf("after setting %v: %v", on, got)
		}
	}
	acltest.WantPrivate(t, dir, 0o700)
	acltest.WantPrivate(t, filepath.Join(dir, "mcp.json"), 0o600)
}

// A damaged file reads as off, the default, and the switch repairs it.
func TestLegacyMCPDamagedFileIsOff(t *testing.T) {
	dir := t.TempDir()
	for _, body := range []string{"", "{not json", `{"legacy":"yes"}`, `[]`} {
		if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if access.LegacyMCP(dir) {
			t.Errorf("%q reads as on", body)
		}
		if err := access.SetLegacyMCP(dir, true); err != nil || !access.LegacyMCP(dir) {
			t.Errorf("%q: turning it on: %v, on %v", body, err, access.LegacyMCP(dir))
		}
	}
}
