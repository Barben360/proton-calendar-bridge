package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/cli"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/probe"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

func mailAccessCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mail-access",
		Short: "E20: may the saved session read mail (its scopes at login and now), and what do a message row, a core event and the calendar settings carry?",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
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
			res, err := probe.MailAccess(cmd.Context(), s, rec)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			acc := func(a probe.Access) string {
				if a.Skipped != "" {
					return "skipped (" + a.Skipped + ")"
				}
				return fmt.Sprintf("HTTP %d, Proton code %d", a.Status, a.Code)
			}
			auto := "absent"
			if res.AutoImportInvite != nil {
				auto = fmt.Sprint(*res.AutoImportInvite)
			}
			text := strings.Join([]string{
				fmt.Sprintf("scopes %v, mail scope %v", res.Scopes, res.HasMailScope),
				"session scopes: " + acc(res.AuthScopes),
				fmt.Sprintf("session scopes %v, mail scope %v", res.SessionScopes, res.HasMailScopeSession),
				"messages: " + acc(res.Messages),
				fmt.Sprintf("message fields: %s", strings.Join(res.MessageFields, ",")),
				fmt.Sprintf("AttachmentInfo %v, Sender.IsProton %v", res.AttachmentInfo, res.SenderIsProton),
				"core event: " + acc(res.CoreEvents),
				fmt.Sprintf("core event has Messages: %v", res.CoreEventHasMessages),
				"settings: " + acc(res.Settings),
				"AutoImportInvite: " + auto,
			}, "\n")
			return cli.Finish(cmd, res, text, nil)
		},
	}
}

func invitationRowsCmd() *cobra.Command {
	var calendar, since string
	c := &cobra.Command{
		Use:   "invitation-rows",
		Short: "E20: the facts (key packets, attendee statuses, card parts) of the calendar's rows modified since a time",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			if calendar == "" || since == "" {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--calendar and --since are required")))
			}
			at, err := time.Parse(time.RFC3339, since)
			if err != nil {
				return cli.Finish(cmd, nil, "", cli.UsageError(fmt.Errorf("--since must be RFC 3339: %w", err)))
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
			rows, err := probe.InvitationRows(cmd.Context(), s, rec, calendar, at)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%d row(s) modified since %s", len(rows), at.UTC().Format(time.RFC3339))
			for _, r := range rows {
				var st []int
				for _, a := range r.Attendees {
					st = append(st, a.Status)
				}
				fmt.Fprintf(&b, "\n  %s uid %s organizer %d keys shared %v address %v calendar %v address-id %v shared-id %v attendees %v parts %v",
					r.ID, r.UID, r.IsOrganizer, r.HasSharedKeyPacket, r.HasAddressKeyPacket, r.HasCalendarKeyPacket,
					r.HasAddressID, r.HasSharedEventID, st, r.Parts)
			}
			return cli.Finish(cmd, rows, b.String(), nil)
		},
	}
	c.Flags().StringVar(&calendar, "calendar", "", "calendar ID (required)")
	c.Flags().StringVar(&since, "since", "", "only rows modified at or after this RFC 3339 time (required)")
	return c
}

func invitationAlarmCmd() *cobra.Command {
	var calendar, event string
	var minutes int
	var yes bool
	c := &cobra.Command{
		Use:   "invitation-alarm",
		Short: "E20: set one personal alarm on an event with PUT .../personal (writes; needs --yes)",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			if calendar == "" || event == "" || minutes <= 0 {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--calendar, --event and a positive --minutes are required")))
			}
			if !yes {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--yes is required: this writes a personal alarm on the event")))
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
			a, err := probe.InvitationAlarm(cmd.Context(), s, rec, calendar, event, minutes)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			return cli.Finish(cmd, a, fmt.Sprintf("personal alarm -PT%dM: %s", minutes, a), nil)
		},
	}
	c.Flags().StringVar(&calendar, "calendar", "", "calendar ID (required)")
	c.Flags().StringVar(&event, "event", "", "event row ID (required)")
	c.Flags().IntVar(&minutes, "minutes", 0, "minutes before the start (required)")
	c.Flags().BoolVar(&yes, "yes", false, "confirm the write")
	return c
}

func invitationRSVPCmd() *cobra.Command {
	var calendar, event, answer, transport string
	var yes bool
	c := &cobra.Command{
		Use:   "invitation-rsvp",
		Short: "E21: answer an invitation as pcb will: upgrade, REPLY email, attendee status (writes and sends email; needs --yes)",
		Long: "Answers the invitation --event of --calendar with --answer, in pcb's order: the upgrade of an auto-added row\n" +
			"(its key re-wrapped to the calendar key), the REPLY email to the organizer (--transport drafts: a draft, its\n" +
			"invite.ics, then the send; direct: POST /mail/v4/messages/send/direct), then the attendee status, written\n" +
			"only once the email left. It prints each step's answer and the row's facts after. The password\n" +
			"(PCB_LAB_PASSWORD, with PCB_LAB_USERNAME) unlocks the keys in memory; the saved session is resumed, never a\n" +
			"new login. Only on the test account: it sends a real email to the organizer.",
		Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			if calendar == "" || event == "" {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--calendar and --event are required")))
			}
			if mail.Answer(answer).PartStat() == "" {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--answer must be accepted, tentative or declined")))
			}
			if transport != probe.TransportDrafts && transport != probe.TransportDirect {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--transport must be drafts or direct")))
			}
			if !yes {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--yes is required: this writes to the event and sends an email to its organizer")))
			}
			user, pass := os.Getenv("PCB_LAB_USERNAME"), os.Getenv("PCB_LAB_PASSWORD")
			if user == "" || pass == "" {
				return cli.Finish(cmd, nil, "", &exitcode.Error{Code: exitcode.Usage,
					Err:  errors.New("PCB_LAB_USERNAME and PCB_LAB_PASSWORD are required (the keys are unlocked with the password)"),
					Hint: "pass-cli run --env-file ~/.config/pcb-live/lab.env -- pcb-lab probe invitation-rsvp ..."})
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
			password := []byte(pass)
			defer clear(password)
			ro := probe.RSVPOptions{CalendarID: calendar, EventID: event, Answer: mail.Answer(answer), Transport: transport,
				Username: user, Password: password}
			if loopback(o.BaseURL) {
				ro.Limiter = rate.NewLimiter(rate.Inf, 1) // a local fake, never Proton
			}
			res, err := probe.RSVP(cmd.Context(), s, rec, ro)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			var st []int
			for _, a := range res.RowAfter.Attendees {
				st = append(st, a.Status)
			}
			after := fmt.Sprintf("row after: keys shared %v address %v address-id %v, attendee statuses %v",
				res.RowAfter.HasSharedKeyPacket, res.RowAfter.HasAddressKeyPacket, res.RowAfter.HasAddressID, st)
			if res.RowAfterNote != "" {
				after = "row after: " + res.RowAfterNote
			}
			text := strings.Join([]string{
				"upgrade: " + res.Upgrade.String(),
				fmt.Sprintf("reply (%s, %s): %s", res.Transport, res.Scheme, res.Reply),
				"draft state after the send: " + orNA(res.DraftStateAfter),
				"attendee status: " + res.Attendee.String(),
				after,
			}, "\n")
			return cli.Finish(cmd, res, text, nil)
		},
	}
	c.Flags().StringVar(&calendar, "calendar", "", "calendar ID (required)")
	c.Flags().StringVar(&event, "event", "", "event row ID (required)")
	c.Flags().StringVar(&answer, "answer", "", "accepted, tentative or declined (required)")
	c.Flags().StringVar(&transport, "transport", "", "drafts or direct (required)")
	c.Flags().BoolVar(&yes, "yes", false, "confirm the writes and the email")
	return c
}

func orNA(s string) string {
	if s == "" {
		return "n/a"
	}
	return s
}

func mailFoldersCmd() *cobra.Command {
	var limit int
	c := &cobra.Command{
		Use:   "mail-folders",
		Short: "The newest messages of the inbox, spam, trash and all-mail folders, as metadata (time, unread, labels, the pcb-e20/e21 test title of the subject): opens nothing, marks nothing read",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			o, err := options(cmd)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			s, err := session.Resume(cmd.Context(), o)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			defer s.Close()
			res, err := probe.MailFolders(cmd.Context(), s, limit)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			var lines []string
			for _, f := range res {
				lines = append(lines, fmt.Sprintf("%s: HTTP %d, Proton code %d, total %d", f.Label, f.Access.Status, f.Access.Code, f.Total))
				for _, m := range f.Messages {
					lines = append(lines, fmt.Sprintf("  %s unread %d attachments %d proton-sender %d labels %v %s",
						m.Time.Format(time.RFC3339), m.Unread, m.NumAttachments, m.SenderIsProton, m.LabelIDs, m.TestTitle))
				}
			}
			return cli.Finish(cmd, res, strings.Join(lines, "\n"), nil)
		},
	}
	c.Flags().IntVar(&limit, "limit", 10, "messages per folder")
	return c
}

func deleteEventCmd() *cobra.Command {
	var calendar, event, hash string
	var yes bool
	c := &cobra.Command{
		Use:   "delete-event",
		Short: "Delete one event row, such as an invitation pcb refuses to delete, after checking its UID hash (writes; needs --yes)",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := stateDirGiven(cmd); err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			if calendar == "" || event == "" || hash == "" {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--calendar, --event and --uid-hash are required (invitation-rows gives the row's id and uid_hash)")))
			}
			if !yes {
				return cli.Finish(cmd, nil, "", cli.UsageError(errors.New("--yes is required: this deletes the event from the test account")))
			}
			o, err := options(cmd)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			s, err := session.Resume(cmd.Context(), o)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			defer s.Close()
			a, err := probe.DeleteEvent(cmd.Context(), s, calendar, event, hash)
			if err != nil {
				return cli.Finish(cmd, nil, "", err)
			}
			return cli.Finish(cmd, a, "delete: "+a.String(), nil)
		},
	}
	c.Flags().StringVar(&calendar, "calendar", "", "calendar ID (required)")
	c.Flags().StringVar(&event, "event", "", "event row ID (required)")
	c.Flags().StringVar(&hash, "uid-hash", "", "the row's uid_hash, as invitation-rows prints it (required)")
	c.Flags().BoolVar(&yes, "yes", false, "confirm the delete")
	return c
}
