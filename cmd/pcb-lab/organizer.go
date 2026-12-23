package main

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/cli"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/probe"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
)

// E24a's commands (spec/HUMAN-CHECKS.md step 18). The guests' addresses
// come from the environment (~/.config/pcb-live/invitations.env), so no
// command line and no output holds one.

// guestVars are the environment variables of the guests, by role.
var guestVars = map[string]string{"proton": "PCB_E20_PROTON_ORGANIZER", "external": "PCB_E20_EXTERNAL_ORGANIZER"}

const organizerHint = "pass-cli run --env-file ~/.config/pcb-live/lab.env --env-file ~/.config/pcb-live/invitations.env -- pcb-lab probe ..."

func guest(role string) (probe.Guest, error) {
	name, ok := guestVars[role]
	if !ok {
		return probe.Guest{}, cli.UsageError(fmt.Errorf("unknown guest %q (proton or external)", role))
	}
	email := os.Getenv(name)
	if email == "" {
		return probe.Guest{}, &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("%s is required", name), Hint: organizerHint}
	}
	return probe.Guest{Role: role, Email: email}, nil
}

// runOrganizer checks the credentials, resumes the session (never a login)
// and runs do.
func runOrganizer(cmd *cobra.Command, calendar string, do func(*session.Session, probe.OrganizerOptions) (probe.OrganizerResult, error)) error {
	user, pass := os.Getenv("PCB_LAB_USERNAME"), os.Getenv("PCB_LAB_PASSWORD")
	if user == "" || pass == "" {
		return cli.Finish(cmd, nil, "", &exitcode.Error{Code: exitcode.Usage,
			Err: errors.New("PCB_LAB_USERNAME and PCB_LAB_PASSWORD are required (the keys are unlocked with the password)"), Hint: organizerHint})
	}
	o, err := options(cmd)
	if err != nil {
		return cli.Finish(cmd, nil, "", err)
	}
	o.Recorder = recorder(cmd)
	s, err := session.Resume(cmd.Context(), o)
	if err != nil {
		return cli.Finish(cmd, nil, "", err)
	}
	defer s.Close()
	password := []byte(pass)
	defer clear(password)
	po := probe.OrganizerOptions{CalendarID: calendar, Username: user, Password: password}
	if loopback(o.BaseURL) {
		po.Limiter = rate.NewLimiter(rate.Inf, 1) // a local fake, never Proton
	}
	res, err := do(s, po)
	if err != nil && res.Row.ID == "" {
		return cli.Finish(cmd, nil, "", err)
	}
	// Once a row exists its facts are printed with the error, for the clean-up.
	var schemes, st []string
	for role, scheme := range res.Schemes {
		schemes = append(schemes, role+" "+scheme)
	}
	sort.Strings(schemes)
	for _, a := range res.Row.Attendees {
		st = append(st, fmt.Sprint(a.Status))
	}
	row := fmt.Sprintf("row: %s uid %s, attendee statuses [%s]", res.Row.ID, res.Row.UID, strings.Join(st, " "))
	if res.RowNote != "" {
		row = "row: " + res.RowNote
	}
	return cli.Finish(cmd, res, strings.Join([]string{
		"create: " + res.Create.String(),
		fmt.Sprintf("email (%s; session key %v): %s", strings.Join(schemes, ", "), res.SessionKeySent, res.Email),
		"draft state after the send: " + orNA(res.DraftStateAfter),
		"add guests: " + res.AddGuests.String(),
		"delete: " + res.Delete.String(),
		row,
	}, "\n"), err)
}

func organizerInviteCmd() *cobra.Command {
	var calendar, title, start string
	var guests []string
	var noKey, yes bool
	c := &cobra.Command{
		Use:   "organizer-invite",
		Short: "E24a: create a meeting and invite the test guests as pcb will: event, REQUEST email, guests (writes and sends email; needs --yes)",
		Long: "Creates a one-hour meeting on --calendar, sends one invitation to every guest of --guests by a draft, then writes\n" +
			"the guests on the event, the Proton ones with its key. --no-session-key leaves X-PM-SESSION-KEY out of the email.\n" +
			"The guests are proton and external, their addresses PCB_E20_PROTON_ORGANIZER and PCB_E20_EXTERNAL_ORGANIZER. The\n" +
			"saved session is resumed, never a new login. Only on the test account: it sends real emails.",
		Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			if calendar == "" || !strings.HasPrefix(title, probe.TitlePrefix) {
				return cli.Finish(cmd, nil, "", cli.UsageError(fmt.Errorf("--calendar and a --title starting with %s are required", probe.TitlePrefix)))
			}
			at, err := time.Parse(time.RFC3339, start)
			if err != nil {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--start must be an RFC 3339 time")))
			}
			if !yes {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--yes is required: this creates an event and sends an email to its guests")))
			}
			var list []probe.Guest
			for _, role := range guests {
				g, err := guest(role)
				if err != nil {
					return cli.Finish(cmd, nil, "", err)
				}
				list = append(list, g)
			}
			return runOrganizer(cmd, calendar, func(s *session.Session, o probe.OrganizerOptions) (probe.OrganizerResult, error) {
				return probe.OrganizerInvite(cmd.Context(), s, recorder(cmd), probe.OrganizerInviteOptions{
					OrganizerOptions: o, Title: title, Start: at, Guests: list, NoSessionKey: noKey})
			})
		},
	}
	c.Flags().StringVar(&calendar, "calendar", "", "calendar ID (required)")
	c.Flags().StringVar(&title, "title", "", "title, starting with "+probe.TitlePrefix+" (required)")
	c.Flags().StringVar(&start, "start", "", "start, RFC 3339 (required)")
	c.Flags().StringSliceVar(&guests, "guests", []string{"proton", "external"}, "who is invited: proton, external")
	c.Flags().BoolVar(&noKey, "no-session-key", false, "leave X-PM-SESSION-KEY out of the email")
	c.Flags().BoolVar(&yes, "yes", false, "confirm the writes and the email")
	return c
}

func organizerCancelCmd() *cobra.Command {
	var calendar, event, hash string
	var yes bool
	c := &cobra.Command{
		Use:   "organizer-cancel",
		Short: "E24a: cancel a meeting organizer-invite created: CANCEL email, then the delete (writes and sends email; needs --yes)",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			if calendar == "" || event == "" || hash == "" {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--calendar, --event and --uid-hash are required (organizer-invite prints the row's id and uid_hash)")))
			}
			if !yes {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--yes is required: this sends a cancellation to the event's guests and deletes it")))
			}
			return runOrganizer(cmd, calendar, func(s *session.Session, o probe.OrganizerOptions) (probe.OrganizerResult, error) {
				return probe.OrganizerCancel(cmd.Context(), s, recorder(cmd), o, event, hash)
			})
		},
	}
	c.Flags().StringVar(&calendar, "calendar", "", "calendar ID (required)")
	c.Flags().StringVar(&event, "event", "", "event row ID (required)")
	c.Flags().StringVar(&hash, "uid-hash", "", "the row's uid_hash (required)")
	c.Flags().BoolVar(&yes, "yes", false, "confirm the email and the delete")
	return c
}

func organizerLookupsCmd() *cobra.Command {
	var from, to string
	c := &cobra.Command{
		Use:   "organizer-lookups",
		Short: "E24a: what Proton answers for addresses that do not exist, and the Proton guest's busy-schedule (reads only)",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			start, err1 := time.Parse(time.RFC3339, from)
			end, err2 := time.Parse(time.RFC3339, to)
			if err1 != nil || err2 != nil || !end.After(start) {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--from and --to must be RFC 3339 times, in order")))
			}
			g, err := guest("proton")
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			o, err := options(cmd)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			rec := recorder(cmd)
			o.Recorder = rec
			s, err := session.Resume(cmd.Context(), o)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			defer s.Close()
			res, err := probe.OrganizerLookups(cmd.Context(), s, rec, nil, g.Email, start, end)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			accessible := "not said"
			if res.IsDataAccessible != nil {
				accessible = fmt.Sprint(*res.IsDataAccessible)
			}
			return cli.Finish(cmd, res, strings.Join([]string{
				fmt.Sprintf("missing Proton address: %s (%s)", res.Missing, res.MissingVerdict),
				fmt.Sprintf("missing domain: %s (%s)", res.NoDomain, res.NoDomainVerdict),
				fmt.Sprintf("busy schedule: %s, fields %v, accessible %s, %d slot(s) %v", res.Busy, res.BusyFields, accessible, res.Slots, res.SlotFields),
			}, "\n"), nil)
		},
	}
	c.Flags().StringVar(&from, "from", "", "start of the busy-schedule window, RFC 3339 (required)")
	c.Flags().StringVar(&to, "to", "", "its end (required)")
	return c
}
