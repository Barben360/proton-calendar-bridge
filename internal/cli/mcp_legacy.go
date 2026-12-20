package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Barben360/proton-calendar-bridge/internal/access"
)

// mcpLegacyData is pcb mcp legacy's result.
type mcpLegacyData struct {
	Enabled bool `json:"enabled"`
}

func (a *app) newMCPLegacy() *cobra.Command {
	return OneOperand(&cobra.Command{
		Use:   "legacy on|off|status",
		Short: "Repeat MCP results as text for older clients, or show whether pcb does",
		Long: "Some MCP clients give their model only the text of a tool's result, not its structured content: " +
			"through them an agent sees \"3 occurrences from … to …\" and no event. On, every result repeats its data as " +
			"JSON text after that line, for every agent. Off (the default), it does not: a client that gives its model both would " +
			"show everything twice. Kept in the state directory; it counts from the next call, with no restart.",
		RunE: func(cmd *cobra.Command, args []string) error {
			dirs, err := resolveDirs(a.Env)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			switch args[0] {
			case "on", "off":
				if err := a.stateOwner(); err != nil {
					return Finish(cmd, nil, "", err)
				}
				if err := access.SetLegacyMCP(dirs.State, args[0] == "on"); err != nil {
					return Finish(cmd, nil, "", fmt.Errorf("save the legacy MCP switch: %w", err))
				}
			case "status":
			default:
				return UsageError(fmt.Errorf("%q takes on, off or status, not %q", cmd.CommandPath(), args[0]))
			}
			d := mcpLegacyData{Enabled: access.LegacyMCP(dirs.State)}
			text := "legacy MCP: off"
			if d.Enabled {
				text = "legacy MCP: on"
			}
			return Finish(cmd, d, text, nil)
		},
	}, "on, off or status")
}
