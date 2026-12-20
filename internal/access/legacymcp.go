package access

import (
	"encoding/json"
	"path/filepath"

	"github.com/Barben360/proton-calendar-bridge/internal/acl"
	"github.com/Barben360/proton-calendar-bridge/internal/atomicfile"
)

// legacyMCP is <state>/mcp.json, the "legacy MCP" switch of pcb mcp legacy
// and pcb-ui's Settings: on, every MCP tool result repeats its structured
// content as JSON text, for clients that give their model the text only.
type legacyMCP struct {
	Legacy bool `json:"legacy"`
}

func legacyMCPPath(stateRoot string) string { return filepath.Join(stateRoot, "mcp.json") }

// LegacyMCP reports whether the switch of stateRoot is on. It reads the
// file each time, so that a running server follows a change made by another
// process. Missing or unreadable, it is off, the default.
func LegacyMCP(stateRoot string) bool {
	b, err := atomicfile.ReadFile(legacyMCPPath(stateRoot))
	if err != nil {
		return false
	}
	var s legacyMCP
	return json.Unmarshal(b, &s) == nil && s.Legacy
}

// SetLegacyMCP turns the switch of stateRoot on or off, making the
// directory when there is none yet.
func SetLegacyMCP(stateRoot string, on bool) error {
	if err := acl.MkdirAll(stateRoot); err != nil {
		return err
	}
	b, err := json.Marshal(legacyMCP{Legacy: on})
	if err != nil {
		return err
	}
	return atomicfile.Write(legacyMCPPath(stateRoot), append(b, '\n'))
}
