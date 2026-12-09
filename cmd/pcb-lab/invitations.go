package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Barben360/proton-calendar-bridge/internal/cli"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/probe"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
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
