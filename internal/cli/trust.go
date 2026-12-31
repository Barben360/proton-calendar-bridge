package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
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
	TrustLookup(ctx context.Context, id, email string) (service.TrustedKeyView, error)
	TrustFetch(ctx context.Context, id, email, confirm string) (service.TrustedMemberView, error)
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
		a.newTrustAdd(), a.newTrustLookup(), a.newTrustList(), a.newTrustRemove())
}

func (a *app) newTrustAdd() *cobra.Command {
	var keyFile, confirm string
	c := OneOperand(selecting(&cobra.Command{
		Use:   "add EMAIL",
		Short: "Trust a member of a shared calendar, so pcb may edit their events",
		Long: "Add a member of a calendar shared with you as trusted. pcb then verifies the parts " +
			"they authored with their public key before re-signing them, so your calendar apps can edit their " +
			"events (a meeting they organised with attendees stays an invitation); a part unsigned or not " +
			"verifying is still refused, and so is any author neither yours nor " +
			"trusted. EMAIL is the member's address as the calendar names it. Give the key one of two ways: " +
			"--key-file PATH, their armored public key (ask the member to send it: exported from Proton's web " +
			"app or with gpg --export on their machine), or fetched from Proton's key server — run " +
			"pcb trust lookup EMAIL, check the fingerprint it shows with the member, then pass it as " +
			"--confirm FINGERPRINT; the fetched key is pinned only when its fingerprint matches, so a key " +
			"rotated in between pins nothing. pcb prints the fingerprint either way — check it with the " +
			"member before relying on it. The change takes effect at the next sign-in. Adding the same " +
			"address again replaces its key.",
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case keyFile != "" && confirm != "":
				return Finish(cmd, nil, "", UsageError(errors.New("pass either --key-file or --confirm, not both")))
			case keyFile == "" && confirm == "":
				return Finish(cmd, nil, "", UsageError(errors.New("pass --key-file PATH (the member's armored public key) or --confirm FINGERPRINT (the fingerprint pcb trust lookup EMAIL shows, checked with the member)")))
			}
			b, id, done, err := a.trustBackendFor(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			defer done()
			if confirm != "" {
				view, err := b.TrustFetch(cmd.Context(), id, args[0], confirm)
				if err != nil {
					return Finish(cmd, nil, "", err)
				}
				return Finish(cmd, view, trustAddText(view), nil)
			}
			raw, err := os.ReadFile(keyFile)
			if err != nil {
				return Finish(cmd, nil, "", UsageError(fmt.Errorf("cannot read the key file: %w", err)))
			}
			view, err := b.TrustAdd(cmd.Context(), id, args[0], string(raw))
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, view, trustAddText(view), nil)
		},
	}), "EMAIL")
	c.Flags().StringVar(&keyFile, "key-file", "", "path of the member's armored public key")
	c.Flags().StringVar(&confirm, "confirm", "", "fingerprint of the key fetched from Proton, confirmed with the member (see pcb trust lookup)")
	return c
}

// newTrustLookup is pcb trust lookup EMAIL: fetch the member's public key
// from Proton's key server and show its fingerprint, pinning nothing.
func (a *app) newTrustLookup() *cobra.Command {
	return OneOperand(selecting(&cobra.Command{
		Use:   "lookup EMAIL",
		Short: "Fetch a member's public key from Proton and show its fingerprint",
		Long: "Fetch EMAIL's public key from Proton's key server (no sign-in needed) and show its " +
			"fingerprint, pinning nothing. Proton's server answers even for an address that does not " +
			"exist, so a fetched fingerprint proves nothing on its own: check it with the member, then " +
			"pin the key with pcb trust add EMAIL --confirm FINGERPRINT. The change takes effect at the " +
			"next sign-in.",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, id, done, err := a.trustBackendFor(cmd)
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			defer done()
			view, err := b.TrustLookup(cmd.Context(), id, args[0])
			if err != nil {
				return Finish(cmd, nil, "", err)
			}
			return Finish(cmd, view, trustLookupText(view), nil)
		},
	}), "EMAIL")
}

// trustLookupText is pcb trust lookup's text: the fingerprint to check with
// the member and the command that pins the key once confirmed. The address
// is quoted for the platform's shell: it comes from the calendar and may
// hold metacharacters, and the line is meant to be pasted.
func trustLookupText(v service.TrustedKeyView) string {
	return fmt.Sprintf(`Key fingerprint for %s: %s
	Check it with the member: Proton's server answers even for an address that does not exist.
	Then pin the key with: pcb trust add %s --confirm %s`, v.Email, v.Fingerprint, shellQuote(runtime.GOOS, v.Email), v.Fingerprint)
}

// shellQuote quotes s as one shell word for goos, so a suggested command
// survives being pasted. POSIX shells take single quotes (embedded quotes
// escaped); Windows cmd and PowerShell both honour double quotes for the
// addresses that occur (an embedded double quote is not escapable in cmd,
// and no quoting is perfect there — the address can always be pasted
// separately).
func shellQuote(goos, s string) string {
	if goos == "windows" {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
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
