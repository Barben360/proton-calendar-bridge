package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

func (a *app) newAccount() *cobra.Command {
	return Group("account", "The Proton accounts pcb holds (add one with pcb login)",
		a.newAccountList(), a.newAccountCalDAV(), a.newAccountMCP(), a.newAccountAnswers(), a.newAccountAliases(), a.newAccountRestart(), a.newAccountRemove())
}

// accountEntry is one account of pcb account list: what the Hub says of
// it and when its cache last synced (nil: never, or not readable).
type accountEntry struct {
	service.AccountInfo
	LastSync *time.Time `json:"last_sync,omitempty"`
	// ProtonAddsInvitations is Proton's "add invitations to the calendar"
	// setting as the daemon last read it; null when unknown.
	ProtonAddsInvitations *bool `json:"proton_adds_invitations"`
}

type accountListData struct {
	Accounts []accountEntry `json:"accounts"`
}

func (a *app) newAccountList() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the accounts: local ID, address, phase, CalDAV, MCP and answers on or off, last sync",
		Long: "List the accounts, pending adds included, sorted by address: the running daemon's view when one " +
			"answers (a stopped account shows stopped), else the files'.",
		Args: NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := a.accountEntries(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, accountListData{list}, accountTable(list), nil)
		},
	}
}

// accountEntries lists the accounts from the daemon when one answers, else
// from the in-process accounts.
func (a *app) accountEntries(cmd *cobra.Command) ([]accountEntry, error) {
	c, err := a.daemon(cmd)
	if err != nil {
		return nil, err
	}
	if c != nil {
		defer func() { _ = c.Close() }()
		st, err := c.Status(cmd.Context())
		if err != nil {
			return nil, err
		}
		out := make([]accountEntry, 0, len(st.Accounts))
		for _, as := range st.Accounts {
			out = append(out, accountEntry{AccountInfo: as.AccountInfo, LastSync: lastSync(as.Login), ProtonAddsInvitations: addsInvitations(as.Health)})
		}
		return out, nil
	}
	h, err := a.hub(cmd)
	if err != nil {
		return nil, err
	}
	defer a.closeHub(h)
	infos := h.Accounts()
	out := make([]accountEntry, 0, len(infos))
	for _, info := range infos {
		e := accountEntry{AccountInfo: info}
		if api, _, err := h.Account(info.ID); err == nil {
			if st, err := api.Status(cmd.Context()); err == nil {
				e.LastSync = lastSync(st)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// addsInvitations is h's reading of Proton's setting, nil when unknown.
func addsInvitations(h *service.Health) *bool {
	if h == nil {
		return nil
	}
	return h.ProtonAddsInvitations
}

// lastSync is the latest sync of st's calendars, nil if none synced.
func lastSync(st service.Status) *time.Time {
	var last *time.Time
	if st.Sync == nil {
		return nil
	}
	for _, c := range st.Sync.Calendars {
		if c.SyncedAt != nil && (last == nil || c.SyncedAt.After(*last)) {
			t := *c.SyncedAt
			last = &t
		}
	}
	return last
}

// noAccountText is pcb account list with no account.
const noAccountText = "No account yet.\nHint: run pcb login"

func accountTable(list []accountEntry) string {
	if len(list) == 0 {
		return noAccountText
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tADDRESS\tPHASE\tCALDAV\tMCP\tANSWERS\tLAST SYNC")
	for _, e := range list {
		phase := e.Phase
		switch {
		case e.Stopped != nil:
			phase = "stopped"
		case e.Pending:
			phase += " (pending)"
		}
		synced := "never"
		if e.LastSync != nil {
			synced = e.LastSync.Format(time.RFC3339)
		}
		address := e.Address
		if address == "" {
			address = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.ID, address, phase, onOff(e.CalDAV), mcpWord(e.AccountInfo), onOff(e.Answers), synced)
	}
	_ = w.Flush() // a strings.Builder does not fail
	return strings.TrimSuffix(b.String(), "\n")
}

// mcpWord is an account's MCP mode as pcb shows it: off, read-only or
// read-write.
func mcpWord(info service.AccountInfo) string {
	if !info.MCP {
		return string(service.MCPOff)
	}
	if info.MCPMode == "" {
		return string(service.MCPReadWrite)
	}
	return string(info.MCPMode)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// accountChange is an account-changing call (ruling R14: through the Hub,
// never the account's own API): over the control socket when a daemon
// answers (ruling R15: a running Hub does not rescan the accounts), else
// on the in-process accounts. Both receive the account's local ID.
type accountChange struct {
	daemon func(ctx context.Context, c *ctl.Client, id string) (service.AccountInfo, error)
	local  func(ctx context.Context, h Hub, id string) (service.AccountInfo, error)
	// confirm, when set, runs once the account is known, before the change.
	confirm func(info service.AccountInfo) error
}

// changeAccount runs ch on cmd's account (selector).
func (a *app) changeAccount(cmd *cobra.Command, ch accountChange) (service.AccountInfo, error) {
	ctx := cmd.Context()
	sel := a.selector(cmd)
	c, err := a.daemon(cmd)
	if err != nil {
		return service.AccountInfo{}, err
	}
	if c != nil {
		defer func() { _ = c.Close() }()
		info, err := daemonAccount(ctx, c, sel)
		if err != nil {
			return service.AccountInfo{}, err
		}
		if ch.confirm != nil {
			if err := ch.confirm(info); err != nil {
				return service.AccountInfo{}, err
			}
		}
		return ch.daemon(ctx, c, info.ID)
	}
	h, err := a.hub(cmd)
	if err != nil {
		return service.AccountInfo{}, err
	}
	defer a.closeHub(h)
	_, info, err := h.Account(sel)
	if err != nil {
		return service.AccountInfo{}, err
	}
	if ch.confirm != nil {
		if err := ch.confirm(info); err != nil {
			return service.AccountInfo{}, err
		}
	}
	return ch.local(ctx, h, info.ID)
}

func (a *app) newAccountCalDAV() *cobra.Command {
	return a.adapterSwitch("caldav", "CalDAV", "on|off", "on or off",
		"Turn the account's CalDAV on or off (off: its clients are refused; its sync pauses only when MCP is off too)",
		func(arg string) (accountChange, string, error) {
			var on bool
			switch arg {
			case "on":
				on = true
			case "off":
			default:
				return accountChange{}, "", UsageError(fmt.Errorf("%q is neither on nor off", arg))
			}
			return accountChange{
				daemon: func(ctx context.Context, c *ctl.Client, id string) (service.AccountInfo, error) {
					return c.SetCalDAV(ctx, id, on)
				},
				local: func(ctx context.Context, h Hub, id string) (service.AccountInfo, error) {
					return h.SetCalDAV(ctx, id, on)
				},
			}, arg, nil
		})
}

// newAccountAnswers is pcb account answers [on|off]: with an operand it sets
// the answers switch (an adapter switch); with none it shows the switch, and
// the activity.
func (a *app) newAccountAnswers() *cobra.Command {
	c := &cobra.Command{
		Use:   "answers [on|off]",
		Short: "Show, or turn on or off, the answers to invitations and their recent activity",
		Long: "With on or off, turn the answers to invitations on or off: on, the replies the account's calendar apps give " +
			"are sent by email (needs Proton to allow mail for the account; off by default). With no operand, show the " +
			"switch, whether Proton lets pcb send email, and the last 100 entries of the activity (one answer writes several), newest first (--json: the same).",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return a.setSwitch(cmd, "Answers", args[0], parseAnswers)
			}
			view, info, err := a.accountAnswers(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, view, answersText(info, view), nil)
		},
	}
	return AtMostOneOperand(selecting(c), "on or off")
}

// parseAnswers reads the operand of pcb account answers.
func parseAnswers(arg string) (accountChange, string, error) {
	return parseOnOff(arg,
		func(ctx context.Context, c *ctl.Client, id string, on bool) (service.AccountInfo, error) {
			return c.SetAnswers(ctx, id, on)
		},
		func(ctx context.Context, h Hub, id string, on bool) (service.AccountInfo, error) {
			return h.SetAnswers(ctx, id, on)
		})
}

// parseAliases reads the operand of pcb account aliases.
func parseAliases(arg string) (accountChange, string, error) {
	return parseOnOff(arg,
		func(ctx context.Context, c *ctl.Client, id string, on bool) (service.AccountInfo, error) {
			return c.SetAliases(ctx, id, on)
		},
		func(ctx context.Context, h Hub, id string, on bool) (service.AccountInfo, error) {
			return h.SetAliases(ctx, id, on)
		})
}

// parseOnOff reads on or off into the change that sets a switch, through
// the daemon or in process.
func parseOnOff(arg string,
	daemon func(ctx context.Context, c *ctl.Client, id string, on bool) (service.AccountInfo, error),
	local func(ctx context.Context, h Hub, id string, on bool) (service.AccountInfo, error),
) (accountChange, string, error) {
	var on bool
	switch arg {
	case "on":
		on = true
	case "off":
	default:
		return accountChange{}, "", UsageError(fmt.Errorf("%q is neither on nor off", arg))
	}
	return accountChange{
		daemon: func(ctx context.Context, c *ctl.Client, id string) (service.AccountInfo, error) {
			return daemon(ctx, c, id, on)
		},
		local: func(ctx context.Context, h Hub, id string) (service.AccountInfo, error) {
			return local(ctx, h, id, on)
		},
	}, arg, nil
}

// newAccountAliases is pcb account aliases on|off, hidden until the switch
// is shown everywhere: it turns on the events of the invitations that
// SimpleLogin forwards from an email alias.
func (a *app) newAccountAliases() *cobra.Command {
	c := a.adapterSwitch("aliases", "Aliases", "on|off", "on or off",
		"Turn on or off the invitations sent to the account's email aliases (SimpleLogin): on, they appear in the calendar "+
			"(needs Proton to allow mail for the account; off by default)", parseAliases)
	c.Hidden = true
	return c
}

// accountAnswers reads the account's answers view: from the daemon when one
// answers, else from the in-process account.
func (a *app) accountAnswers(cmd *cobra.Command) (service.AnswersView, service.AccountInfo, error) {
	ctx, sel := cmd.Context(), a.selector(cmd)
	c, err := a.daemon(cmd)
	if err != nil {
		return service.AnswersView{}, service.AccountInfo{}, err
	}
	if c != nil {
		defer func() { _ = c.Close() }()
		info, err := daemonAccount(ctx, c, sel)
		if err != nil {
			return service.AnswersView{}, info, err
		}
		view, err := c.Answers(ctx, info.ID)
		return view, info, err
	}
	h, err := a.hub(cmd)
	if err != nil {
		return service.AnswersView{}, service.AccountInfo{}, err
	}
	defer a.closeHub(h)
	_, info, err := h.Account(sel)
	if err != nil {
		return service.AnswersView{}, info, err
	}
	view, err := h.Answers(ctx, info.ID)
	return view, info, err
}

// answersText is pcb account answers' text: the switch, what Proton allows,
// where replies come from (the address invited, an alias included: the
// account's is only the usual one) and the activity, newest first.
func answersText(info service.AccountInfo, v service.AnswersView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Answers of %s: %s.\n", accountName(info), onOff(v.On))
	mail := "unknown (a running pcb checks)"
	if v.MailAvailable != nil {
		mail = map[bool]string{true: "yes", false: "no"}[*v.MailAvailable]
	}
	fmt.Fprintf(&b, "Proton lets pcb send email: %s.\n", mail)
	if v.From != "" {
		fmt.Fprintf(&b, "Replies are sent from the address you were invited on (usually %s).\n", service.Display(v.From))
	}
	if len(v.Activity) == 0 {
		b.WriteString("No activity yet.")
		return b.String()
	}
	b.WriteString("Activity, newest first:")
	for _, e := range v.Activity {
		fmt.Fprintf(&b, "\n  %s  %s", e.At.UTC().Format(time.RFC3339), e.Text)
	}
	return b.String()
}

func (a *app) newAccountMCP() *cobra.Command {
	return a.adapterSwitch("mcp", "MCP", "off|read-only|read-write", "off, read-only or read-write",
		"Set what agents may do with the account: off (they do not see it; its sync pauses only when CalDAV is off too), "+
			"read-only (they read, every change is refused, whatever their profile or token) or read-write (as their profile or token allows: everything for pcb mcp's default profile; on is read-write too)",
		func(arg string) (accountChange, string, error) {
			mode, err := service.ParseMCPMode(arg)
			if err != nil {
				return accountChange{}, "", err
			}
			return accountChange{
				daemon: func(ctx context.Context, c *ctl.Client, id string) (service.AccountInfo, error) {
					return c.SetMCP(ctx, id, mode)
				},
				local: func(ctx context.Context, h Hub, id string) (service.AccountInfo, error) {
					return h.SetMCP(ctx, id, mode)
				},
			}, string(mode), nil
		})
}

// adapterSwitch is pcb account <use> <values>: an adapter switch (named
// adapter in its output), set through the daemon when one answers, else on
// the in-process accounts. parse reads the operand (what names its values)
// into the change and the word the output says it was set to.
func (a *app) adapterSwitch(use, adapter, values, what, short string,
	parse func(arg string) (accountChange, string, error),
) *cobra.Command {
	return OneOperand(selecting(&cobra.Command{
		Use:   use + " " + values,
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.setSwitch(cmd, adapter, args[0], parse)
		},
	}), what)
}

// setSwitch sets an adapter switch to the value arg names (see adapterSwitch)
// and says so.
func (a *app) setSwitch(cmd *cobra.Command, adapter, arg string, parse func(arg string) (accountChange, string, error)) error {
	ch, word, err := parse(arg)
	if err != nil {
		return Finish(cmd, nil, "", err)
	}
	info, err := a.changeAccount(cmd, ch)
	if err != nil {
		return Finish(cmd, nil, "", err)
	}
	return Finish(cmd, info, fmt.Sprintf("%s of %s: %s.", adapter, accountName(info), word), nil)
}

func (a *app) newAccountRestart() *cobra.Command {
	return selecting(&cobra.Command{
		Use:   "restart",
		Short: "Restart the account's serve loop after it stopped on an error (see pcb status)",
		Args:  NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			served := false
			info, err := a.changeAccount(cmd, accountChange{
				daemon: func(ctx context.Context, c *ctl.Client, id string) (service.AccountInfo, error) {
					served = true
					return c.Restart(ctx, id)
				},
				local: func(ctx context.Context, h Hub, id string) (service.AccountInfo, error) {
					return h.Restart(ctx, id)
				},
			})
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			text := "Account " + accountName(info) + " restarted."
			if !served {
				text = "No pcb daemon is running: " + accountName(info) + " is served again at the next pcb serve."
			}
			return Finish(cmd, info, text, nil)
		},
	})
}

func (a *app) newAccountRemove() *cobra.Command {
	var yes bool
	c := selecting(&cobra.Command{
		Use:   "remove",
		Short: "Sign the account out, then forget it: its directory, cache and CalDAV passwords are deleted",
		Long: "Sign the account out (its Proton session revoked), then delete its directory: its event cache and its " +
			"CalDAV passwords go with it. Through pcb serve when it runs. It asks for a confirmation; --yes gives " +
			"it (without a terminal, or with --non-interactive, --yes is required: exit 10).",
		Args: NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info, err := a.changeAccount(cmd, accountChange{
				confirm: func(info service.AccountInfo) error {
					if yes {
						return nil
					}
					return a.confirmRemove(cmd, info)
				},
				daemon: func(ctx context.Context, c *ctl.Client, id string) (service.AccountInfo, error) {
					return c.Remove(ctx, id, service.LogoutRequest{})
				},
				local: func(ctx context.Context, h Hub, id string) (service.AccountInfo, error) {
					return h.Remove(ctx, id, service.LogoutRequest{})
				},
			})
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, info, "Account "+accountName(info)+" removed.", nil)
		},
	})
	c.Flags().BoolVar(&yes, "yes", false, "remove without asking")
	return c
}

// confirmRemove asks the person to type "remove" before info goes; without
// a person it fails naming --yes (exit 10).
func (a *app) confirmRemove(cmd *cobra.Command, info service.AccountInfo) error {
	if !a.interactive(cmd) {
		return &exitcode.Error{Code: exitcode.MustAct, Err: errors.New("removing " + accountName(info) + " deletes its CalDAV passwords: confirm with --yes"),
			Hint: "pcb account remove --account " + info.ID + " --yes"}
	}
	q := "Remove " + accountName(info) + "? It is signed out and its directory deleted, CalDAV passwords included. Type remove to confirm: "
	answer, err := a.Term.ReadLine(cmd.Context(), q)
	if err != nil {
		return noAnswer(cmd.Context(), "confirmation", err)
	}
	if strings.TrimSpace(answer) != "remove" {
		return &exitcode.Error{Code: exitcode.MustAct, Err: errors.New("not confirmed: nothing was changed"),
			Hint: "type remove at the prompt, or pass --yes"}
	}
	return nil
}
