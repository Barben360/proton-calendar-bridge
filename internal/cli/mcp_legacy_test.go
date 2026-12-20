package cli_test

import (
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Barben360/proton-calendar-bridge/internal/access"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
)

func TestMCPLegacySwitch(t *testing.T) {
	r := newRig(t, nil)
	for _, tc := range []struct {
		arg, text string
		on        bool
	}{
		{"status", "legacy MCP: off", false},
		{"on", "legacy MCP: on", true},
		{"status", "legacy MCP: on", true},
		{"off", "legacy MCP: off", false},
	} {
		r.want(exitcode.OK, "mcp", "legacy", tc.arg)
		if got := strings.TrimSpace(r.out.String()); got != tc.text || access.LegacyMCP(r.dirs.State) != tc.on {
			t.Errorf("%s: %q, kept %v", tc.arg, got, access.LegacyMCP(r.dirs.State))
		}
	}
	r.want(exitcode.OK, "mcp", "legacy", "on", "--json")
	var d map[string]any
	mustUnmarshal(t, r.envelope().Data, &d)
	if len(d) != 1 || d["enabled"] != true {
		t.Errorf("data = %v, want enabled true", d)
	}
	r.want(exitcode.Usage, "mcp", "legacy", "maybe")
	if !access.LegacyMCP(r.dirs.State) {
		t.Error("a refused argument changed the switch")
	}
}

// wantLegacyFollows checks that the server cs talks to follows the switch
// of the state directory without a restart.
func wantLegacyFollows(t *testing.T, r *rig, cs *sdkmcp.ClientSession) {
	t.Helper()
	for _, want := range []int{1, 2, 1} {
		if err := access.SetLegacyMCP(r.dirs.State, want == 2); err != nil {
			t.Fatal(err)
		}
		res, err := cs.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "status", Arguments: map[string]any{}})
		if err != nil || res.IsError || len(res.Content) != want {
			t.Fatalf("legacy %v: status %+v, err %v, want %d texts", want == 2, res, err, want)
		}
	}
}
