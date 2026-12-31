package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// The trust commands manage the members of a shared calendar the account
// trusts: pcb verifies the parts they authored with their public
// keys before re-signing them, so calendar apps can edit their events. With
// no trusted member, pcb refuses those edits as before.

// trustBackend is what the trust commands call, on the daemon's socket
// (ctl.Client) or on the in-process hub (cli.Hub): both take the account's
// local ID.
type trustBackend interface {
	TrustList(ctx context.Context, id string) ([]service.TrustedMemberView, error)
	TrustAdd(ctx context.Context, id, email, armoredKey string) (service.TrustedMemberView, error)
	TrustRemove(ctx context.Context, id, email string) ([]service.TrustedMemberView, error)
}

// trustListData is the --json data of trust list and trust remove: list
// commands wrap their array, as calendar list and client list do.
type trustListData struct {
	Members []service.TrustedMemberView `json:"members"`
}

// trustBackendFor resolves the command's account and returns the backend to
// call — the daemon's client when one answers, else the in-process hub —
// its local ID and the cleanup.
func (a *app) trustBackendFor(cmd *cobra.Command) (trustBackend, string, func(), error) {
	ctx, sel := cmd.Context(), a.selector(cmd)
	c, err := a.daemon(cmd)
	if err != nil {
		return nil, "", nil, err
	}
	if c != nil {
		info, err := daemonAccount(ctx, c, sel)
		if err != nil {
			_ = c.Close()
			return nil, "", nil, err
		}
		return c, info.ID, func() { _ = c.Close() }, nil
	}
	h, err := a.hub(cmd)
	if err != nil {
		return nil, "", nil, err
	}
	_, info, err := h.Account(sel)
	if err != nil {
		a.closeHub(h)
		return nil, "", nil, err
	}
	return h, info.ID, func() { a.closeHub(h) }, nil
}

func (a *app) newTrust() *cobra.Command {
	return Group("trust", "Trusted members of shared calendars (whose events pcb may edit)",
		a.newTrustAdd(), a.newTrustList(), a.newTrustRemove())
}

func (a *app) newTrustAdd() *cobra.Command {
	var keyFile string
	c := OneOperand(selecting(&cobra.Command{
		Use:   "add EMAIL",
		Short: "Trust a member of a shared calendar, so pcb may edit their events",
		Long: "Add a member of a calendar shared with you as trusted. pcb then verifies the parts " +
			"they authored with their public key before re-signing them, so your calendar apps can edit their " +
			"events (a meeting they organised with attendees stays an invitation); a part unsigned or not " +
			"verifying is still refused, and so is any author neither yours nor " +
			"trusted. EMAIL is the member's address as the calendar names it. --key-file is the path of their " +
			"armored public key (ask the member to send it: exported from Proton's web app or with gpg --export " +
			"on their machine); pcb prints its " +
			"fingerprint — check it with the member before relying on it. The change takes effect at the next " +
			"sign-in. Adding the same address again replaces its key.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if keyFile == "" {
				return Finish(cmd, nil, "", UsageError(errors.New("--key-file is required: the path of the member's armored public key")))
			}
			raw, err := os.ReadFile(keyFile)
			if err != nil {
				return Finish(cmd, nil, "", UsageError(fmt.Errorf("cannot read the key file: %w", err)))
			}
			b, id, done, err := a.trustBackendFor(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			defer done()
			view, err := b.TrustAdd(cmd.Context(), id, args[0], string(raw))
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, view, trustAddText(view), nil)
		},
	}), "EMAIL")
	c.Flags().StringVar(&keyFile, "key-file", "", "path of the member's armored public key (required)")
	return c
}

// trustAddText is pcb trust add's text: the member, the fingerprint to check
// and when the change takes effect.
func trustAddText(v service.TrustedMemberView) string {
	return fmt.Sprintf(`Trusted %s.
	Key fingerprint: %s
	Check it with the member before relying on it.
	Takes effect at the next sign-in.`, v.Email, v.Fingerprint)
}

func (a *app) newTrustList() *cobra.Command {
	return selecting(&cobra.Command{
		Use:   "list",
		Short: "List the trusted members of shared calendars",
		Long: "List the members of shared calendars the account trusts: their address, their key's " +
			"fingerprint and when they were added. With none, pcb refuses to edit another member's events, as " +
			"before the feature.",
		Args: NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			b, id, done, err := a.trustBackendFor(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			defer done()
			list, err := b.TrustList(cmd.Context(), id)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, trustListData{Members: list}, trustListText(list), nil)
		},
	})
}

// trustListText is pcb trust list's text.
func trustListText(list []service.TrustedMemberView) string {
	if len(list) == 0 {
		return "No trusted members: pcb refuses to edit another member's events."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Trusted members (%d):\n", len(list))
	for _, m := range list {
		fmt.Fprintf(&b, "  %s\n    fingerprint %s\n    added %s\n", m.Email, m.Fingerprint, m.Added.Format("2006-01-02"))
	}
	fmt.Fprintln(&b, "Changes take effect at the next sign-in.")
	return b.String()
}

func (a *app) newTrustRemove() *cobra.Command {
	return OneOperand(selecting(&cobra.Command{
		Use:   "remove EMAIL",
		Short: "Stop trusting a member of a shared calendar",
		Long: "Remove a trusted member: pcb refuses to edit their events again (their parts are no " +
			"longer verified before re-signing). The change takes effect at the next sign-in.",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, id, done, err := a.trustBackendFor(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			defer done()
			list, err := b.TrustRemove(cmd.Context(), id, args[0])
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, trustListData{Members: list}, fmt.Sprintf("Removed %s. %d trusted members left; the change takes effect at the next sign-in.", args[0], len(list)), nil)
		},
	}), "EMAIL")
}
