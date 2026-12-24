package service

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// A meeting the account organises: bob accepted (with a comment), cat may
// come. It is on 2026-11-15, 10:00 to 11:00 Paris time; testNow is the 12th.
const (
	bobStored = "ATTENDEE;CN=Bob B;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=tokbob:mailto:bob@x.test"
	catStored = "ATTENDEE;CN=Cat;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=tokcat:mailto:cat@x.test"
	bobServed = "ATTENDEE;CN=Bob B;ROLE=REQ-PARTICIPANT;RSVP=TRUE;PARTSTAT=ACCEPTED:mailto:bob@x.test"
	catServed = "ATTENDEE;CN=Cat;ROLE=REQ-PARTICIPANT;RSVP=TRUE;PARTSTAT=TENTATIVE:mailto:cat@x.test"
	danSent   = "ATTENDEE;CN=\"Dan, D.\";PARTSTAT=NEEDS-ACTION;ROLE=REQ-PARTICIPANT:mailto:dan@x.test"

	organizerLine = "ORGANIZER;CN=Me Myself:mailto:" + meEmail

	bobStatus     = `{"Token":"tokbob","Status":3,"Comment":{"Message":"see you","Type":0}}`
	catStatus     = `{"Token":"tokcat","Status":1,"Comment":null}`
	guestStatuses = "[" + bobStatus + "," + catStatus + "]"
)

var danToken = mail.AttendeeToken(planUID, "dan@x.test")

func danStored() string {
	return "ATTENDEE;CN=\"Dan, D.\";ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=" + danToken + ":mailto:dan@x.test"
}

func danStatus() string { return `{"Token":"` + danToken + `","Status":0,"Comment":null}` }

// organisedParts adds the organizer and the guests' lines to parts.
func organisedParts(parts map[ical.PartKind]string, guests ...string) map[ical.PartKind]string {
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "\r\nEND:VEVENT", "\r\n"+organizerLine+"\r\nEND:VEVENT", 1)
	parts[ical.Attendees] = frag(append([]string{"UID:" + planUID, stamp}, guests...)...)
	return parts
}

func meetingSeed() seed {
	return seed{id: "row-m", parts: organisedParts(masterParts(), bobStored, catStored), attendees: guestStatuses, isOrganizer: new(1)}
}

// meetingBody is what a calendar app sends back for meetingSeed unchanged.
func meetingBody() []string {
	return append(masterBody(), organizerLine, bobServed, catServed)
}

// inviteDefaults are planDefaults with the invites switch on.
func inviteDefaults(t *testing.T) Defaults {
	d := planDefaults(t)
	d.Answers, d.Invites = true, true
	d.Organizer = gpa.Address{ID: meAddrID, Email: meEmail, DisplayName: "Me Myself"}
	d.Addresses = []string{meEmail, aliasEmail}
	return d
}

// told lists an InviteWrite's groups as "kind:to[:changed]", in order.
func told(w *InviteWrite) string {
	if w == nil {
		return "nobody"
	}
	var out []string
	for _, g := range w.Groups {
		s := map[mail.InviteKind]string{mail.KindInvitation: "request", mail.KindUpdate: "update", mail.KindCancel: "cancel"}[g.Kind]
		if g.Update != (g.Kind == mail.KindUpdate) {
			s += "(Update is wrong)"
		}
		s += ":" + strings.ReplaceAll(strings.Join(g.To, ","), "@x.test", "")
		if len(g.Changed) > 0 {
			var fields []string
			for _, f := range g.Changed {
				fields = append(fields, string(f))
			}
			s += ":" + strings.Join(fields, "+")
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// email is group g's invite.ics as BuildInvite renders it, unfolded.
func email(t *testing.T, g InviteGroup, d Defaults) string {
	t.Helper()
	in := mail.Invite{Kind: g.Kind, From: d.Organizer.Email, FromName: d.Organizer.DisplayName, Changed: g.Changed, Now: d.Now}
	for _, ev := range g.Events {
		in.Events = append(in.Events, mail.InviteEvent{Event: ev, SharedEventID: "shared"})
	}
	m, err := mail.BuildInvite(in)
	if err != nil {
		t.Fatalf("BuildInvite: %v", err)
	}
	return strings.ReplaceAll(string(m.ICS), "\r\n ", "")
}

// linesOf are the lines of a part or an email called name, in order.
func linesOf(text, name string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n ", ""), "\r\n") {
		if strings.HasPrefix(l, name+":") || strings.HasPrefix(l, name+";") {
			out = append(out, l)
		}
	}
	return out
}

func groupOf(t *testing.T, rows ...cache.StoredRow) Group {
	t.Helper()
	return OpenGroup(cache.Group{UID: planUID, Rows: rows}, groupKeys(t))
}

// asStored is the row Proton holds once o was written as row id.
func (o opened) asStored(t *testing.T, id string) cache.StoredRow {
	t.Helper()
	return seed{id: id, parts: o.parts, attendees: o.field("Attendees"), notifications: o.field("Notifications"), isOrganizer: new(1)}.row(t)
}

// written plays what p writes over the stored rows, its guests told: the
// row created before the emails, then its Body. It returns the last write,
// opened, and the row it leaves.
func written(t *testing.T, p WritePlan, d Defaults, rows ...cache.StoredRow) (opened, cache.StoredRow) {
	t.Helper()
	if p.Invite == nil {
		t.Fatal("the plan tells nobody")
	}
	if len(p.Ops) != 0 || len(p.Personal) != 0 {
		t.Fatalf("a plan that tells guests has ops %s and %d personal writes", describe(p), len(p.Personal))
	}
	if len(p.Invite.Before) > 0 {
		if len(rows) > 0 || len(p.Invite.Before) != 1 || !p.Created {
			t.Fatalf("%d operations before the emails over %d rows, created %v", len(p.Invite.Before), len(rows), p.Created)
		}
		rows = []cache.StoredRow{open(t, p.Invite.Before[0], nil).asStored(t, "row-new")}
	}
	w, err := PlanTold(groupOf(t, rows...), p.Invite.Body, d)
	if err != nil {
		t.Fatalf("PlanTold: %v", err)
	}
	o := open(t, onlyUpdate(t, w, rows[0].ID), &rows[0])
	return o, o.asStored(t, rows[0].ID)
}

const (
	summaryEdit = "SUMMARY:Planning"
	startLine   = "DTSTART;TZID=Europe/Paris:20261115T100000"
	endLine     = "DTEND;TZID=Europe/Paris:20261115T110000"
)

// at is the swaps that move the meeting to day d of November, from hour h.
func at(d, h int) map[string]string {
	return map[string]string{
		startLine: fmt.Sprintf("DTSTART;TZID=Europe/Paris:202611%02dT%02d0000", d, h),
		endLine:   fmt.Sprintf("DTEND;TZID=Europe/Paris:202611%02dT%02d0000", d, h+1),
	}
}

func merged(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// dayAfter is a write time the day after the meeting.
var dayAfter = time.Date(2026, 11, 16, 8, 30, 0, 0, time.UTC)

// inviteCase is a save (or, body nil, a delete) of the meeting.
type inviteCase struct {
	name string
	body []string
	now  time.Time // zero: testNow

	groups string // told's list; "nobody": Ops are planned
	ops    string // describe's list, for nobody
	// What is written in the end, but for a delete.
	seq       string
	attendees []string
	statuses  string
	removed   string // RemovedAttendeeAddresses, "<absent>" when none
	emailSeqs []string

	off string // with the switch off: describe's list, or the refusal's code
}

func inviteCases(t *testing.T) []inviteCase {
	title := map[string]string{"SUMMARY:Standup": summaryEdit}
	both, one := []string{bobStored, catStored}, []string{bobStored}
	bobReset, catReset := `{"Token":"tokbob","Status":0,"Comment":{"Message":"see you","Type":0}}`, `{"Token":"tokcat","Status":0,"Comment":null}`
	noCat := map[string]string{catServed: ""}
	return []inviteCase{
		{name: "title changed", body: with(t, meetingBody(), title),
			groups: "update:bob,cat:title", seq: "SEQUENCE:2", emailSeqs: []string{"SEQUENCE:2"}, attendees: both, statuses: guestStatuses, removed: "<absent>", off: "[update:row-m]"},
		{name: "every text changed", body: with(t, meetingBody(), merged(title, map[string]string{"DESCRIPTION:Daily sync": "DESCRIPTION:Weekly"}), "LOCATION:Room 2"),
			groups: "update:bob,cat:title+place+description", seq: "SEQUENCE:2", emailSeqs: []string{"SEQUENCE:2"}, attendees: both, statuses: guestStatuses, removed: "<absent>", off: "[update:row-m]"},
		{name: "moved one hour", body: with(t, meetingBody(), at(15, 11)),
			groups: "update:bob,cat:time", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:3"}, attendees: both, statuses: "[" + bobReset + "," + catReset + "]", removed: "<absent>", off: "[update:row-m]"},
		{name: "made all day", body: with(t, meetingBody(), map[string]string{startLine: "DTSTART;VALUE=DATE:20261115", endLine: "DTEND;VALUE=DATE:20261116"}),
			groups: "update:bob,cat:time", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:3"}, attendees: both, statuses: "[" + bobReset + "," + catReset + "]", removed: "<absent>", off: "[update:row-m]"},
		{name: "made weekly", body: with(t, meetingBody(), nil, "RRULE:FREQ=WEEKLY;COUNT=3"),
			groups: "update:bob,cat:time", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:3"}, attendees: both, statuses: "[" + bobReset + "," + catReset + "]", removed: "<absent>", off: "[update:row-m]"},
		{name: "dan added", body: with(t, meetingBody(), nil, danSent),
			groups: "request:dan", seq: "SEQUENCE:2", emailSeqs: []string{"SEQUENCE:2"}, attendees: append(slices.Clone(both), danStored()), statuses: "[" + bobStatus + "," + catStatus + "," + danStatus() + "]", removed: "<absent>", off: RefuseAttendeeChange},
		{name: "dan added and moved", body: with(t, meetingBody(), at(15, 11), danSent),
			groups: "update:bob,cat:time request:dan", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:3", "SEQUENCE:3"}, attendees: append(slices.Clone(both), danStored()), statuses: "[" + bobReset + "," + catReset + "," + danStatus() + "]", removed: "<absent>", off: RefuseAttendeeChange},
		{name: "cat removed", body: with(t, meetingBody(), noCat),
			groups: "cancel:cat", seq: "SEQUENCE:2", emailSeqs: []string{"SEQUENCE:2"}, attendees: one, statuses: "[" + bobStatus + "]", removed: `["cat@x.test"]`, off: RefuseAttendeeChange},
		{name: "cat removed, dan added, new title", body: with(t, meetingBody(), merged(noCat, title), danSent),
			groups: "cancel:cat update:bob:title request:dan", seq: "SEQUENCE:2", emailSeqs: []string{"SEQUENCE:2", "SEQUENCE:2", "SEQUENCE:2"}, attendees: []string{bobStored, danStored()}, statuses: "[" + bobStatus + "," + danStatus() + "]", removed: `["cat@x.test"]`, off: RefuseAttendeeChange},
		{name: "cat removed and moved", body: with(t, meetingBody(), merged(noCat, at(15, 11))),
			groups: "cancel:cat update:bob:time", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:2", "SEQUENCE:3"}, attendees: one, statuses: "[" + bobReset + "]", removed: `["cat@x.test"]`, off: RefuseAttendeeChange},
		{name: "all removed", body: with(t, meetingBody(), map[string]string{bobServed: "", catServed: ""}),
			groups: "cancel:bob,cat", seq: "SEQUENCE:2", emailSeqs: []string{"SEQUENCE:2"}, statuses: "[]", removed: `["bob@x.test","cat@x.test"]`, off: RefuseAttendeeChange},
		{name: "deleted", groups: "cancel:bob,cat", emailSeqs: []string{"SEQUENCE:3"}, off: "[delete:row-m]"},

		{name: "an alarm changed", body: with(t, meetingBody(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}),
			groups: "nobody", ops: "[update:row-m]", seq: "SEQUENCE:2", attendees: both, statuses: guestStatuses, removed: "<absent>", off: "[update:row-m]"},
		{name: "TRANSP changed", body: with(t, meetingBody(), map[string]string{"TRANSP:OPAQUE": "TRANSP:TRANSPARENT"}),
			groups: "nobody", ops: "[update:row-m]", seq: "SEQUENCE:2", attendees: both, statuses: guestStatuses, removed: "<absent>", off: "[update:row-m]"},
		{name: "Thunderbird's and the stamp's lines changed", body: with(t, meetingBody(), map[string]string{"X-MOZ-GENERATION:3": "X-MOZ-GENERATION:4", stamp: "DTSTAMP:20261112T080000Z"}),
			groups: "nobody", ops: "[update:row-m]", seq: "SEQUENCE:2", attendees: both, statuses: guestStatuses, removed: "<absent>", off: "[update:row-m]"},
		{name: "bob's PARTSTAT changed", body: with(t, meetingBody(), map[string]string{bobServed: strings.Replace(bobServed, "ACCEPTED", "DECLINED", 1)}),
			groups: "nobody", ops: "[]", off: "[]"},
		{name: "sent back unchanged", body: meetingBody(), groups: "nobody", ops: "[]", off: "[]"},

		{name: "over, moved within the past", now: dayAfter, body: with(t, meetingBody(), at(14, 10)),
			groups: "nobody", ops: "[update:row-m]", seq: "SEQUENCE:3", attendees: both, statuses: guestStatuses, removed: "<absent>", off: "[update:row-m]"},
		{name: "over, cat removed", now: dayAfter, body: with(t, meetingBody(), noCat),
			groups: "nobody", ops: "[update:row-m]", seq: "SEQUENCE:2", attendees: one, statuses: "[" + bobStatus + "]", removed: `["cat@x.test"]`, off: RefuseAttendeeChange},
		{name: "over, deleted", now: dayAfter, groups: "nobody", ops: "[delete:row-m]", off: "[delete:row-m]"},
		{name: "over, moved to tomorrow", now: dayAfter, body: with(t, meetingBody(), at(17, 10)),
			groups: "update:bob,cat:time", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:3"}, attendees: both, statuses: "[" + bobReset + "," + catReset + "]", removed: "<absent>", off: "[update:row-m]"},
		{name: "to come, moved into the past", body: with(t, meetingBody(), at(10, 10)),
			groups: "update:bob,cat:time", seq: "SEQUENCE:3", emailSeqs: []string{"SEQUENCE:3"}, attendees: both, statuses: "[" + bobReset + "," + catReset + "]", removed: "<absent>", off: "[update:row-m]"},
	}
}

// Design §7.2, a row each: whom the save tells and in what order, the
// SEQUENCE of each email, and what Proton holds in the end.
func TestPlanInvite(t *testing.T) {
	stored := meetingSeed().row(t)
	for _, c := range inviteCases(t) {
		t.Run(c.name, func(t *testing.T) {
			d := inviteDefaults(t)
			if !c.now.IsZero() {
				d.Now = c.now
			}
			var p WritePlan
			var err error
			if c.body == nil {
				p, err = PlanDeleteTelling(groupOf(t, stored), d)
			} else {
				p, err = Plan(groupOf(t, stored), parse(t, cal(c.body)), d)
			}
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if got := told(p.Invite); got != c.groups {
				t.Fatalf("told %q, want %q", got, c.groups)
			}
			var o opened
			if p.Invite == nil {
				if got := describe(p); got != c.ops {
					t.Fatalf("ops = %s, want %s", got, c.ops)
				}
				if c.seq == "" {
					return
				}
				o = open(t, p.Ops[0], &stored)
			} else {
				var seqs []string
				for _, g := range p.Invite.Groups {
					seqs = append(seqs, linesOf(email(t, g, d), "SEQUENCE")...)
				}
				if !slices.Equal(seqs, c.emailSeqs) {
					t.Errorf("the emails' SEQUENCEs = %q, want %q", seqs, c.emailSeqs)
				}
				if p.Invite.Delete != (c.body == nil) || len(p.Invite.Before) != 0 || p.Created {
					t.Errorf("Delete %v, %d ops before the emails, Created %v", p.Invite.Delete, len(p.Invite.Before), p.Created)
				}
				if c.body == nil {
					if len(p.Ops) != 0 {
						t.Errorf("ops = %s, want none", describe(p))
					}
					return
				}
				var after cache.StoredRow
				o, after = written(t, p, d, stored)
				// The same save again, once written: nobody is told twice.
				again, err := Plan(groupOf(t, after), parse(t, cal(c.body)), d)
				if err != nil || again.Invite != nil || len(again.Ops) != 0 {
					t.Errorf("the same body again: told %q, ops %s, %v; want nothing", told(again.Invite), describe(again), err)
				}
			}
			if got := lineOf(o.parts[ical.SharedSigned], "SEQUENCE"); got != c.seq {
				t.Errorf("stored %q, want %q", got, c.seq)
			}
			if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, c.attendees) {
				t.Errorf("ATTENDEE lines\n%q\nwant\n%q", got, c.attendees)
			}
			if got := o.field("Attendees"); got != c.statuses {
				t.Errorf("Attendees = %s\nwant %s", got, c.statuses)
			}
			if got := o.field("RemovedAttendeeAddresses"); got != c.removed {
				t.Errorf("RemovedAttendeeAddresses = %s, want %s", got, c.removed)
			}
			if got := o.field("IsOrganizer"); got != "1" {
				t.Errorf("IsOrganizer = %s, want 1", got)
			}
		})
	}
}

// A new meeting is created without its guests, who are invited, then added.
func TestPlanInviteNewMeeting(t *testing.T) {
	d := inviteDefaults(t)
	body := append(masterBody(), organizerLine, "ATTENDEE;CN=Bob B:mailto:bob@x.test", "ATTENDEE:mailto:cat@x.test")
	p, err := Plan(Group{UID: planUID}, parse(t, cal(body)), d)
	if err != nil {
		t.Fatal(err)
	}
	if got := told(p.Invite); got != "request:bob,cat" {
		t.Fatalf("told %q, want request:bob,cat", got)
	}
	if len(p.Invite.Before) != 1 || p.Invite.Before[0].Create == nil {
		t.Fatalf("%d operations before the emails, want one create", len(p.Invite.Before))
	}
	before := open(t, p.Invite.Before[0], nil)
	if a, ok := before.parts[ical.Attendees]; ok || strings.Contains(strings.Join([]string{before.parts[ical.SharedSigned], before.parts[ical.SharedEncrypted]}, ""), "ATTENDEE") {
		t.Errorf("the event is created with its guests: %q", a)
	}
	if got := before.field("Attendees") + before.field("IsOrganizer"); got != "[]1" {
		t.Errorf("created with Attendees and IsOrganizer %s, want []1", got)
	}
	if got := lineOf(before.parts[ical.SharedSigned], "ORGANIZER"); got != organizerLine {
		t.Errorf("created with %q, want %q", got, organizerLine)
	}
	o, _ := written(t, p, d)
	bob, cat := mail.AttendeeToken(planUID, "bob@x.test"), mail.AttendeeToken(planUID, "cat@x.test")
	want := []string{
		"ATTENDEE;CN=Bob B;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=" + bob + ":mailto:bob@x.test",
		"ATTENDEE;CN=cat@x.test;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=" + cat + ":mailto:cat@x.test",
	}
	if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, want) {
		t.Errorf("ATTENDEE lines\n%q\nwant\n%q", got, want)
	}
	if got, want := o.field("Attendees"), fmt.Sprintf(`[{"Token":%q,"Status":0,"Comment":null},{"Token":%q,"Status":0,"Comment":null}]`, bob, cat); got != want {
		t.Errorf("Attendees = %s, want %s", got, want)
	}
	if want := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC); !p.Invite.Ends.Equal(want) {
		t.Errorf("Ends = %v, want the meeting's end %v", p.Invite.Ends, want)
	}
	if want := []string{"bob@x.test", "cat@x.test", meEmail, aliasEmail}; !slices.Equal(p.Unresolved, want) {
		t.Errorf("Unresolved = %q, want %q", p.Unresolved, want)
	}
	t.Run("a series is one row", func(t *testing.T) {
		p, err := Plan(Group{UID: planUID}, parse(t, cal(with(t, body, nil, "RRULE:FREQ=WEEKLY;COUNT=3"))), d)
		if err != nil || told(p.Invite) != "request:bob,cat" {
			t.Fatalf("told %q, %v", told(p.Invite), err)
		}
		if got := linesOf(email(t, p.Invite.Groups[0], d), "RRULE"); !slices.Contains(got, "RRULE:FREQ=WEEKLY;COUNT=3") {
			t.Errorf("the invitation's RRULEs, its zone's included = %q", got)
		}
		if want := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC); !p.Invite.Ends.Equal(want) {
			t.Errorf("Ends = %v, want the last occurrence's %v", p.Invite.Ends, want)
		}
	})
	t.Run("already over", func(t *testing.T) {
		d := d
		d.Now = dayAfter
		p, err := Plan(Group{UID: planUID}, parse(t, cal(body)), d)
		if err != nil || p.Invite != nil || !p.Created {
			t.Fatalf("told %q, created %v, %v; want a silent create", told(p.Invite), p.Created, err)
		}
		o := open(t, onlyCreate(t, p), nil)
		if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, want) {
			t.Errorf("ATTENDEE lines\n%q\nwant\n%q", got, want)
		}
		if !strings.Contains(o.field("Attendees"), bob) || !strings.Contains(o.field("Attendees"), cat) {
			t.Errorf("Attendees = %s, want both guests", o.field("Attendees"))
		}
	})
	t.Run("moved to an earlier day", func(t *testing.T) {
		// The write is still owed until the end the guests knew.
		p, err := Plan(groupOf(t, meetingSeed().row(t)), parse(t, cal(with(t, meetingBody(), at(10, 10)))), d)
		if err != nil || p.Invite == nil || !p.Invite.Ends.Equal(time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("told %q, %v; want Ends at the stored end", told(p.Invite), err)
		}
	})
	t.Run("a series without end", func(t *testing.T) {
		d := d
		d.Now = time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)
		p, err := Plan(Group{UID: planUID}, parse(t, cal(with(t, body, nil, "RRULE:FREQ=WEEKLY"))), d)
		if err != nil || told(p.Invite) != "request:bob,cat" || !p.Invite.Ends.IsZero() {
			t.Errorf("told %q, %v; want its guests invited, and no Ends", told(p.Invite), err)
		}
	})
	t.Run("a plan that could not be written tells nobody", func(t *testing.T) {
		off := with(t, body, nil, "RRULE:FREQ=WEEKLY;BYDAY=MO") // the 15th is a Sunday
		_, err := Plan(Group{UID: planUID}, parse(t, cal(off)), d)
		refusedWith(t, err, "pcb:"+string(ical.UnsupportedRecurrence))
	})
}

// The emails hold what their guests must see: the names the client gave, the
// answers so far (none once the meeting moved), the removed guests alone in
// their cancellation, with the meeting as they know it.
func TestPlanInviteEmails(t *testing.T) {
	d := inviteDefaults(t)
	g := groupOf(t, meetingSeed().row(t))
	emails := func(body []string) []string {
		t.Helper()
		p, err := Plan(g, parse(t, cal(body)), d)
		if err != nil || p.Invite == nil {
			t.Fatalf("told %q, %v", told(p.Invite), err)
		}
		var out []string
		for _, g := range p.Invite.Groups {
			out = append(out, email(t, g, d))
		}
		return out
	}
	answered := func(line, status string) string {
		return strings.Replace(line, ":mailto:", ";PARTSTAT="+status+":mailto:", 1)
	}
	got := emails(with(t, meetingBody(), map[string]string{"SUMMARY:Standup": summaryEdit, catServed: ""}, danSent))
	if len(got) != 3 {
		t.Fatalf("%d emails, want 3", len(got))
	}
	if lines := linesOf(got[0], "ATTENDEE"); !slices.Equal(lines, []string{"ATTENDEE:mailto:cat@x.test"}) {
		t.Errorf("the cancellation's guests = %q, want cat alone", lines)
	}
	if lines := linesOf(got[0], "SUMMARY"); !slices.Equal(lines, []string{"SUMMARY:Standup"}) {
		t.Errorf("the cancellation's title = %q, want the one cat knows", lines)
	}
	want := []string{answered(bobStored, "ACCEPTED"), answered(danStored(), "NEEDS-ACTION")}
	for name, ics := range map[string]string{"update": got[1], "invitation": got[2]} {
		if lines := linesOf(ics, "ATTENDEE"); !slices.Equal(lines, want) {
			t.Errorf("the %s's guests\n%q\nwant\n%q", name, lines, want)
		}
		if lines := linesOf(ics, "SUMMARY"); !slices.Equal(lines, []string{summaryEdit}) {
			t.Errorf("the %s's title = %q", name, lines)
		}
	}
	got = emails(with(t, meetingBody(), at(15, 11)))
	if lines, want := linesOf(got[0], "ATTENDEE"), []string{answered(bobStored, "NEEDS-ACTION"), answered(catStored, "NEEDS-ACTION")}; !slices.Equal(lines, want) {
		t.Errorf("the moved meeting's guests\n%q\nwant\n%q", lines, want)
	}
	p, err := PlanDeleteTelling(g, d)
	if err != nil || p.Invite == nil {
		t.Fatalf("delete: told %q, %v", told(p.Invite), err)
	}
	cancel := email(t, p.Invite.Groups[0], d)
	if lines := linesOf(cancel, "ATTENDEE"); !slices.Equal(lines, []string{"ATTENDEE:mailto:bob@x.test", "ATTENDEE:mailto:cat@x.test"}) {
		t.Errorf("the deleted meeting's guests = %q", lines)
	}
	if lines := linesOf(cancel, "ORGANIZER"); !slices.Equal(lines, []string{organizerLine}) {
		t.Errorf("the deleted meeting's organizer = %q", lines)
	}
}

// noDots is a canonical form for Gmail alone, as Proton's: no dots.
func noDots(email string) string {
	local, domain, _ := strings.Cut(email, "@")
	if domain == "gmail.com" {
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + domain
}

// Design §6, §7.2: the person's own addresses are dropped, and a guest there
// under two spellings is one guest, whose token stands on Proton's canonical
// address.
func TestPlanInviteFiltersOwnAndDuplicates(t *testing.T) {
	d := inviteDefaults(t)
	d.Keyless = func(email string) bool { return email == "locked@pcb.test" }
	body := parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE;CN=Me;ROLE=CHAIR;PARTSTAT=ACCEPTED:mailto:"+meEmail,
		"ATTENDEE:mailto:"+strings.ToUpper(aliasEmail), "ATTENDEE:mailto:locked@pcb.test",
		"ATTENDEE;CN=Bob:mailto:Bob.B@gmail.com", "ATTENDEE;CN=Bobby:MAILTO:bobb@gmail.com", "ATTENDEE:mailto:BOB.B@gmail.com")))
	p, err := Plan(Group{UID: planUID}, body, d)
	if err != nil {
		t.Fatal(err)
	}
	if got := told(p.Invite); got != "request:Bob.B@gmail.com,bobb@gmail.com" {
		t.Errorf("without the canonical addresses, told %q", got)
	}
	if want := []string{"bob.b@gmail.com", "bobb@gmail.com", meEmail, aliasEmail}; !slices.Equal(p.Unresolved, want) {
		t.Errorf("Unresolved = %q, want %q", p.Unresolved, want)
	}
	d.Canonical = noDots
	if p, err = Plan(Group{UID: planUID}, body, d); err != nil {
		t.Fatal(err)
	}
	if got := told(p.Invite); got != "request:Bob.B@gmail.com" {
		t.Errorf("told %q, want request:Bob.B@gmail.com", got)
	}
	if len(p.Unresolved) != 0 {
		t.Errorf("Unresolved = %q with the canonical addresses", p.Unresolved)
	}
	o, _ := written(t, p, d)
	token := mail.AttendeeToken(planUID, "bobb@gmail.com")
	want := []string{"ATTENDEE;CN=Bob;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=" + token + ":mailto:Bob.B@gmail.com"}
	if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, want) {
		t.Errorf("ATTENDEE lines %q, want %q", got, want)
	}
	if got, want := o.field("Attendees"), `[{"Token":"`+token+`","Status":0,"Comment":null}]`; got != want {
		t.Errorf("Attendees = %s, want %s", got, want)
	}

	// Proton's canonical form of one of the person's addresses is theirs too,
	// however either is spelt.
	for _, own := range []string{"mealias@pcb.test", "me.alias+work@pcb.test", "m.e@pcb.test", "ME+x@pcb.test"} {
		t.Run("the person as "+own, func(t *testing.T) {
			d := d
			d.Canonical = func(email string) string {
				local, domain, _ := strings.Cut(email, "@")
				local, _, _ = strings.Cut(local, "+")
				return strings.ReplaceAll(local, ".", "") + "@" + domain
			}
			for name, g := range map[string]Group{"new": {UID: planUID}, "a guest added": group(t, seed{id: "row-m", parts: masterParts()})} {
				p, err := Plan(g, parse(t, cal(append(masterBody(), "ATTENDEE:mailto:bob@x.test", "ATTENDEE:mailto:"+own))), d)
				if err != nil || told(p.Invite) != "request:bob" {
					t.Fatalf("%s: told %q, %v; want request:bob", name, told(p.Invite), err)
				}
				if got := linesOf(email(t, p.Invite.Groups[0], d), "ATTENDEE"); len(got) != 1 {
					t.Errorf("%s: the invitation's guests = %q, want bob alone", name, got)
				}
			}
			p, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), "ATTENDEE:mailto:"+own))), d)
			if err != nil || p.Invite != nil {
				t.Errorf("alone: told %q, %v; want nobody", told(p.Invite), err)
			}
		})
	}
	t.Run("the person's canonical addresses unknown", func(t *testing.T) {
		bob := parse(t, cal(append(masterBody(), "ATTENDEE:mailto:bob@x.test")))
		d := d
		d.Canonical = func(email string) string {
			if email == aliasEmail {
				return ""
			}
			return email
		}
		if p, err := Plan(Group{UID: planUID}, bob, d); err == nil {
			t.Errorf("one was not asked: told %q, want a fault", told(p.Invite))
		}
		d = inviteDefaults(t)
		d.Addresses = nil
		if p, err := Plan(Group{UID: planUID}, bob, d); err == nil {
			t.Errorf("none is given: told %q, want a fault", told(p.Invite))
		}
	})
	t.Run("the person alone", func(t *testing.T) {
		alone := parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE;ROLE=CHAIR:mailto:"+meEmail)))
		p, err := Plan(Group{UID: planUID}, alone, d)
		if err != nil || p.Invite != nil {
			t.Fatalf("told %q, %v; want nobody", told(p.Invite), err)
		}
		if o := open(t, onlyCreate(t, p), nil); o.parts[ical.Attendees] != "" || o.field("Attendees") != "[]" {
			t.Errorf("the person is stored as a guest: %q, %s", o.parts[ical.Attendees], o.field("Attendees"))
		}
	})
	t.Run("the person added to a meeting", func(t *testing.T) {
		p, err := Plan(groupOf(t, meetingSeed().row(t)), parse(t, cal(with(t, meetingBody(), nil, "ATTENDEE;ROLE=CHAIR:mailto:"+meEmail))), d)
		if err != nil || p.Invite != nil || len(p.Ops) != 0 {
			t.Errorf("told %q, ops %s, %v; want nothing", told(p.Invite), describe(p), err)
		}
	})
	t.Run("a stored guest under another spelling", func(t *testing.T) {
		line := "ATTENDEE;CN=Bob;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=tokbob:mailto:Bob.B@gmail.com"
		g := groupOf(t, seed{id: "row-m", parts: organisedParts(masterParts(), line), attendees: "[" + bobStatus + "]"}.row(t))
		p, err := Plan(g, parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE:mailto:bobb@gmail.com"))), d)
		if err != nil || p.Invite != nil || len(p.Ops) != 0 {
			t.Errorf("told %q, ops %s, %v; want nothing", told(p.Invite), describe(p), err)
		}
	})
	t.Run("one of a stored guest's two spellings removed", func(t *testing.T) {
		dot, plain := "ATTENDEE;X-PM-TOKEN=tokbob:mailto:bob.b@gmail.com", "ATTENDEE;X-PM-TOKEN=tokcat:mailto:bobb@gmail.com"
		g := groupOf(t, seed{id: "row-m", parts: organisedParts(masterParts(), dot, plain), attendees: guestStatuses}.row(t))
		p, err := Plan(g, parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE:mailto:bobb@gmail.com"))), d)
		if err != nil || p.Invite != nil {
			t.Fatalf("told %q, %v; want nobody: the guest stays", told(p.Invite), err)
		}
		o := open(t, onlyUpdate(t, p, "row-m"), &g.Rows[0].StoredRow)
		if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, []string{plain}) {
			t.Errorf("ATTENDEE lines %q, want %q", got, plain)
		}
	})
	t.Run("one of two stored lines of one token removed", func(t *testing.T) {
		d := inviteDefaults(t) // no canonical address: the token tells
		dot, plain := "ATTENDEE;X-PM-TOKEN=tokbob:mailto:bob.b@gmail.com", "ATTENDEE;X-PM-TOKEN=tokbob:mailto:bobb@gmail.com"
		stored := seed{id: "row-m", parts: organisedParts(masterParts(), dot, plain), attendees: "[" + bobStatus + "]"}.row(t)
		p, err := Plan(groupOf(t, stored), parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE:mailto:bobb@gmail.com"))), d)
		if err != nil || p.Invite != nil {
			t.Fatalf("told %q, %v; want nobody: the guest stays", told(p.Invite), err)
		}
		o := open(t, onlyUpdate(t, p, "row-m"), &stored)
		if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, []string{plain}) {
			t.Errorf("ATTENDEE lines %q, want %q", got, plain)
		}
		if got := o.field("Attendees") + o.field("RemovedAttendeeAddresses"); got != "["+bobStatus+"]<absent>" {
			t.Errorf("Attendees and RemovedAttendeeAddresses = %s, want the guest's answer kept and nobody removed", got)
		}
		// Both removed, or the meeting deleted: one email, and no status left.
		p, err = Plan(groupOf(t, stored), parse(t, cal(append(masterBody(), organizerLine))), d)
		if err != nil || told(p.Invite) != "cancel:bob.b@gmail.com" {
			t.Fatalf("both removed: told %q, %v; want one cancellation", told(p.Invite), err)
		}
		if o, _ := written(t, p, d, stored); o.field("Attendees") != "[]" {
			t.Errorf("both removed: Attendees = %s, want []", o.field("Attendees"))
		}
		if p, err := PlanDeleteTelling(groupOf(t, stored), d); err != nil || told(p.Invite) != "cancel:bob.b@gmail.com" {
			t.Errorf("deleted: told %q, %v; want one cancellation", told(p.Invite), err)
		}
	})
	t.Run("an added guest whose canonical address was not asked", func(t *testing.T) {
		d := d
		d.Canonical = func(string) string { return "" }
		if p, err := Plan(Group{UID: planUID}, body, d); err == nil {
			t.Errorf("told %q, want a fault: the token would be wrong", told(p.Invite))
		}
	})
	t.Run("a guest without an address", func(t *testing.T) {
		_, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE;CN=Ann:invalid:nomail"))), d)
		refusedWith(t, err, RefuseAttendeeChange)
	})
}

// Design §6: the organizer is the calendar's address; pcb never invites in
// someone else's name, nor from a calendar shared with the account.
func TestPlanInviteOrganizer(t *testing.T) {
	d := inviteDefaults(t)
	guest := "ATTENDEE:mailto:bob@x.test"
	for name, c := range map[string]struct {
		sent    []string
		display string
		want    string
	}{
		"none":                             {nil, "Me Myself", organizerLine},
		"another of the account's":         {[]string{"ORGANIZER;CN=Alias:mailto:" + aliasEmail}, "Me Myself", organizerLine},
		"the calendar's, under a client's": {[]string{"ORGANIZER;CN=Other:mailto:" + meEmail}, "Me Myself", organizerLine},
		"a name to quote":                  {nil, `Me: "M", Myself`, `ORGANIZER;CN="Me: 'M', Myself":mailto:` + meEmail},
		"no name":                          {nil, "", "ORGANIZER;CN=" + meEmail + ":mailto:" + meEmail},
	} {
		t.Run(name, func(t *testing.T) {
			d := d
			d.Organizer.DisplayName = c.display
			p, err := Plan(Group{UID: planUID}, parse(t, cal(append(append(masterBody(), c.sent...), guest))), d)
			if err != nil || told(p.Invite) != "request:bob" {
				t.Fatalf("told %q, %v", told(p.Invite), err)
			}
			o, _ := written(t, p, d)
			if got := linesOf(o.parts[ical.SharedSigned], "ORGANIZER"); !slices.Equal(got, []string{c.want}) {
				t.Errorf("stored %q, want %q", got, c.want)
			}
			if got := linesOf(email(t, p.Invite.Groups[0], d), "ORGANIZER"); !slices.Equal(got, []string{c.want}) {
				t.Errorf("the invitation's %q, want %q", got, c.want)
			}
		})
	}
	t.Run("the client's changed alone", func(t *testing.T) {
		p, err := Plan(groupOf(t, meetingSeed().row(t)), parse(t, cal(with(t, meetingBody(), map[string]string{organizerLine: "ORGANIZER;CN=Alias:mailto:" + aliasEmail}))), d)
		if err != nil || p.Invite != nil || len(p.Ops) != 0 {
			t.Errorf("told %q, ops %s, %v; want nothing", told(p.Invite), describe(p), err)
		}
	})
	foreign := "ORGANIZER;CN=Ann:mailto:ann@x.test"
	t.Run("a stranger's", func(t *testing.T) {
		_, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), foreign, guest))), d)
		refusedWith(t, err, RefuseInvitation)
		_, err = Plan(groupOf(t, meetingSeed().row(t)), parse(t, cal(with(t, meetingBody(), map[string]string{organizerLine: foreign}))), d)
		refusedWith(t, err, RefuseInvitation)
	})
	t.Run("a stranger's without guests", func(t *testing.T) {
		p, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), foreign))), d)
		if err != nil || p.Invite != nil {
			t.Fatalf("told %q, %v; want an event of the account's own", told(p.Invite), err)
		}
		if got := lineOf(open(t, onlyCreate(t, p), nil).parts[ical.SharedSigned], "ORGANIZER"); got != foreign {
			t.Errorf("stored %q, want it as sent", got)
		}
	})
	t.Run("a calendar shared with the account", func(t *testing.T) {
		s := keySet(t)
		a := &calendar.Access{Type: calendar.Normal, Permissions: 112, PassphraseVerified: true, PassphraseChecked: true,
			Primary: ring(t, s.cal), Signer: ring(t, s.me)}
		shared := writeDefaults(WithAccountURL(t.Context()), a, testNow, ownTest, true, true)
		_, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), organizerLine, guest))), shared)
		refusedWith(t, err, RefuseAttendeeChange)
	})
	t.Run("the calendar's address unknown", func(t *testing.T) {
		d := d
		d.Organizer = gpa.Address{}
		if p, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), guest))), d); err == nil {
			t.Errorf("told %q, want a fault", told(p.Invite))
		}
		// Nothing to tell needs no address.
		if _, err := Plan(groupOf(t, meetingSeed().row(t)), parse(t, cal(with(t, meetingBody(), map[string]string{"TRANSP:OPAQUE": "TRANSP:TRANSPARENT"}))), d); err != nil {
			t.Errorf("a save nobody is told of: %v", err)
		}
	})
}

// Every address Own or Keyless takes for the account's is asked for: an
// address left out could be invited under another spelling.
func TestAccountAddresses(t *testing.T) {
	addrs := []gpa.Address{
		{Email: "Open@pcb.test", Status: gpa.AddressStatusEnabled},
		{Email: "Locked@pcb.test", Status: gpa.AddressStatusEnabled},
		{Email: "off@pcb.test", Status: gpa.AddressStatusDisabled},
	}
	own := map[string]*crypto.KeyRing{"open@pcb.test": nil, "unlocked.off@pcb.test": nil}
	got := accountAddresses(addrs, own, "Login@pcb.test", "Alias@alias.test")
	if want := []string{"alias@alias.test", "locked@pcb.test", "login@pcb.test", "open@pcb.test", "unlocked.off@pcb.test"}; !slices.Equal(got, want) {
		t.Errorf("addresses %q, want %q", got, want)
	}
	if got := accountAddresses(nil, nil, "", ""); len(got) != 0 {
		t.Errorf("addresses %q, want none", got)
	}
}

// An added guest's ROLE: optional is kept, anything else is required (design
// §7.3), stored, in the emails and as served.
func TestPlanInviteRole(t *testing.T) {
	d := inviteDefaults(t)
	for sent, want := range map[string]string{
		"": "REQ-PARTICIPANT", ";ROLE=REQ-PARTICIPANT": "REQ-PARTICIPANT", ";ROLE=CHAIR": "REQ-PARTICIPANT", ";ROLE=NON-PARTICIPANT": "REQ-PARTICIPANT",
		";ROLE=OPT-PARTICIPANT": "OPT-PARTICIPANT", ";ROLE=opt-participant": "OPT-PARTICIPANT",
	} {
		t.Run(sent, func(t *testing.T) {
			p, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), "ATTENDEE"+sent+":mailto:bob@x.test"))), d)
			if err != nil || told(p.Invite) != "request:bob" {
				t.Fatalf("told %q, %v", told(p.Invite), err)
			}
			role := func(what string, lines []string) {
				t.Helper()
				if len(lines) != 1 || !strings.Contains(lines[0], ";ROLE="+want+";") {
					t.Errorf("%s %q, want ROLE=%s", what, lines, want)
				}
			}
			role("emailed", linesOf(email(t, p.Invite.Groups[0], d), "ATTENDEE"))
			o, after := written(t, p, d)
			role("stored", linesOf(o.parts[ical.Attendees], "ATTENDEE"))
			served, err := ical.MergeEvent(texts(groupOf(t, after).Rows[0].Event.Parts))
			if err != nil {
				t.Fatal(err)
			}
			ical.ApplyRow(&served, "", map[string]int{mail.AttendeeToken(planUID, "bob@x.test"): 0})
			role("served", linesOf(string(served.Bytes()), "ATTENDEE"))
		})
	}
}

// An all-day meeting is over once its day is over everywhere: 12 hours after
// its end at midnight UTC. A timed one is over at its end.
func TestPlanInviteOver(t *testing.T) {
	allDay := map[string]string{startLine: "DTSTART;VALUE=DATE:20261115", endLine: "DTEND;VALUE=DATE:20261116"}
	parts := organisedParts(masterParts(), bobStored, catStored)
	for old, line := range allDay {
		parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], old, line, 1)
	}
	for _, c := range []struct {
		name string
		g    Group
		body []string
		end  time.Time
	}{
		{"all day", group(t, seed{id: "row-m", fullDay: true, parts: parts, attendees: guestStatuses}), with(t, meetingBody(), allDay), time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)},
		{"timed", group(t, meetingSeed()), meetingBody(), time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)},
	} {
		title := parse(t, cal(with(t, c.body, map[string]string{"SUMMARY:Standup": summaryEdit})))
		for _, at := range []struct {
			now                    time.Time
			changed, fresh, delete string
		}{
			{c.end.Add(-time.Second), "update:bob,cat:title", "request:bob,cat", "cancel:bob,cat"},
			{c.end, "nobody", "nobody", "nobody"},
		} {
			d := inviteDefaults(t)
			d.Now = at.now
			p, err := Plan(c.g, title, d)
			if err != nil || told(p.Invite) != at.changed {
				t.Errorf("%s at %v, changed: told %q, %v; want %q", c.name, at.now, told(p.Invite), err, at.changed)
			}
			if p.Invite != nil && !p.Invite.Ends.After(at.now) {
				t.Errorf("%s at %v: Ends = %v, already past: the write still owed would be given up", c.name, at.now, p.Invite.Ends)
			}
			if p, err := Plan(Group{UID: planUID}, title, d); err != nil || told(p.Invite) != at.fresh {
				t.Errorf("%s at %v, new: told %q, %v; want %q", c.name, at.now, told(p.Invite), err, at.fresh)
			}
			if p, err := PlanDeleteTelling(c.g, d); err != nil || told(p.Invite) != at.delete {
				t.Errorf("%s at %v, deleted: told %q, %v; want %q", c.name, at.now, told(p.Invite), err, at.delete)
			}
		}
	}
}

// Ruling P4: a guest added with SCHEDULE-AGENT=CLIENT or NONE is stored with
// it, and pcb never emails them, not even later.
func TestPlanInviteScheduleAgent(t *testing.T) {
	for _, agent := range []string{"CLIENT", "NONE"} {
		t.Run(agent, func(t *testing.T) {
			d := inviteDefaults(t)
			sent := strings.Replace(danSent, ":mailto:", ";SCHEDULE-AGENT="+strings.ToLower(agent)+":mailto:", 1)
			stored := meetingSeed().row(t)
			p, err := Plan(groupOf(t, stored), parse(t, cal(with(t, meetingBody(), nil, sent))), d)
			if err != nil || p.Invite != nil {
				t.Fatalf("told %q, %v; want nobody", told(p.Invite), err)
			}
			// Nobody is emailed, but dan's token still stands on his address.
			if want := []string{"bob@x.test", "cat@x.test", "dan@x.test", meEmail, aliasEmail}; !slices.Equal(p.Unresolved, want) {
				t.Errorf("Unresolved = %q, want %q", p.Unresolved, want)
			}
			o := open(t, onlyUpdate(t, p, "row-m"), &stored)
			line := strings.Replace(danStored(), ":mailto:", ";SCHEDULE-AGENT="+agent+":mailto:", 1)
			if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, []string{bobStored, catStored, line}) {
				t.Errorf("ATTENDEE lines %q, want dan's %q", got, line)
			}
			if got, want := o.field("Attendees"), "["+bobStatus+","+catStatus+","+danStatus()+"]"; got != want {
				t.Errorf("Attendees = %s, want %s", got, want)
			}
			withDan := o.asStored(t, "row-m")
			served := with(t, meetingBody(), nil, sent)
			for name, c := range map[string]struct {
				body []string
				want string
			}{
				"title":       {with(t, served, map[string]string{"SUMMARY:Standup": summaryEdit}), "update:bob,cat:title"},
				"he goes":     {meetingBody(), "nobody"},
				"all removed": {with(t, served, map[string]string{bobServed: "", catServed: "", sent: ""}), "cancel:bob,cat"},
			} {
				if p, err := Plan(groupOf(t, withDan), parse(t, cal(c.body)), d); err != nil || told(p.Invite) != c.want {
					t.Errorf("%s: told %q, %v; want %q", name, told(p.Invite), err, c.want)
				}
			}
			if p, err := PlanDeleteTelling(groupOf(t, withDan), d); err != nil || told(p.Invite) != "cancel:bob,cat" {
				t.Errorf("deleted: told %q, %v; want cancel:bob,cat", told(p.Invite), err)
			}
		})
	}
}

// One occurrence of a meeting with guests cannot be told of yet: refused as
// today's guest changes are, never saved in silence. Without guests, a series
// is written as before.
func TestPlanInviteOneOccurrenceRefused(t *testing.T) {
	d := inviteDefaults(t)
	exdate := "EXDATE;TZID=Europe/Paris:20261129T100000"
	series := func(extra ...string) seed {
		p := organisedParts(seriesParts("SEQUENCE:2"), bobStored, catStored)
		for _, l := range extra {
			p[ical.SharedSigned] = strings.Replace(p[ical.SharedSigned], "\r\nEND:VEVENT", "\r\n"+l+"\r\nEND:VEVENT", 1)
		}
		return seed{id: "row-m", parts: p, attendees: guestStatuses}
	}
	body := append(seriesBody("SEQUENCE:2"), organizerLine, bobServed, catServed)
	exception := append(exceptionBody(22, "SEQUENCE:2"), organizerLine, bobServed, catServed)
	x22 := seed{id: "row-x22", rid: rid(22), parts: organisedParts(exceptionParts(22, "SEQUENCE:2"), bobStored, catStored), attendees: guestStatuses}
	for name, c := range map[string]struct {
		g    Group
		body string
	}{
		"an occurrence changed":            {group(t, series()), cal(body, exception)},
		"an occurrence deleted":            {group(t, series()), cal(append(slices.Clone(body), exdate))},
		"an occurrence brought back":       {group(t, series(exdate)), cal(body)},
		"a changed occurrence deleted":     {group(t, series(), x22), cal(body)},
		"a new series with one changed":    {Group{UID: planUID}, cal(body, exception)},
		"an occurrence without its series": {group(t, x22), cal(exception)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Plan(c.g, parse(t, c.body), d)
			refusedWith(t, err, RefuseAttendeeChange)
		})
	}
	t.Run("a series with a changed occurrence deleted", func(t *testing.T) {
		_, err := PlanDeleteTelling(group(t, series(), x22), d)
		refusedWith(t, err, RefuseAttendeeChange)
		over := d
		over.Now = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
		if p, err := PlanDeleteTelling(group(t, series(), x22), over); err != nil || describe(p) != "[delete:row-m delete:row-x22]" {
			t.Errorf("once over: ops %s, %v; want both rows deleted", describe(p), err)
		}
	})
	t.Run("the whole series changed", func(t *testing.T) {
		b := with(t, append(slices.Clone(body), exdate), map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY;COUNT=4"})
		p, err := Plan(group(t, series(exdate)), parse(t, cal(b)), d)
		if err != nil || told(p.Invite) != "update:bob,cat:time" {
			t.Fatalf("told %q, %v; want update:bob,cat:time", told(p.Invite), err)
		}
	})
	t.Run("without guests", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: seriesParts("SEQUENCE:1")})
		in := parse(t, cal(append(seriesBody("SEQUENCE:1"), exdate), append(exceptionBody(22, "SEQUENCE:1"), "ATTENDEE;ROLE=CHAIR:mailto:"+meEmail)))
		p, err := Plan(g, in, d)
		if err != nil || describe(p) != "[update:row-m create]" || p.Invite != nil {
			t.Errorf("ops %s, told %q, %v; want the series written", describe(p), told(p.Invite), err)
		}
	})
}

// A meeting pcb cannot read, or whose guests are not proven to be the ones
// the account wrote, is deleted without an email (ruling M4-R27); per-user
// data, which says nothing of the guests, does not silence it.
func TestPlanInviteDeleteOfAnUnprovenMeeting(t *testing.T) {
	d := inviteDefaults(t)
	unsigned := func(s *seed) { s.unsigned = []ical.PartKind{ical.Attendees} }
	for name, c := range map[string]struct {
		fault  func(*seed)
		want   string
		untold string // the title of the meeting whose guests are not told, "none"
		now    time.Time
	}{
		"unreadable":                    {fault: func(s *seed) { s.otherCal = true }, want: "nobody"},
		"guests signed by someone else": {fault: func(s *seed) { s.foreign = []ical.PartKind{ical.Attendees} }, want: "nobody", untold: "Standup"},
		"guests unsigned":               {fault: unsigned, want: "nobody", untold: "Standup"},
		"guests unsigned, over":         {fault: unsigned, want: "nobody", untold: "none", now: dayAfter},
		"no guest but the person": {fault: func(s *seed) {
			unsigned(s)
			s.parts = organisedParts(masterParts(), "ATTENDEE;X-PM-TOKEN=tokme:mailto:"+meEmail)
		}, want: "nobody", untold: "none"},
		"someone else's invitation":  {fault: func(s *seed) { s.invitation = true; s.isOrganizer = new(0) }, want: "nobody", untold: "none"},
		"a personal part":            {fault: func(s *seed) { s.personal = "own" }, want: "cancel:bob,cat", untold: "none"},
		"a personal part unreadable": {fault: func(s *seed) { s.personal = "undecryptable" }, want: "cancel:bob,cat", untold: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			s := meetingSeed()
			c.fault(&s)
			d := d
			if !c.now.IsZero() {
				d.Now = c.now
			}
			p, err := PlanDeleteTelling(group(t, s), d)
			untold := "none"
			if p.Untold != nil {
				untold = p.Untold.Title
			}
			if untold != c.untold {
				t.Errorf("deleted without telling the guests of %q, want %q", untold, c.untold)
			}
			if err != nil || told(p.Invite) != c.want {
				t.Fatalf("told %q, %v; want %q", told(p.Invite), err, c.want)
			}
			if c.want == "nobody" && describe(p) != "[delete:row-m]" {
				t.Errorf("ops = %s, want the row deleted", describe(p))
			}
		})
	}
	t.Run("without guests", func(t *testing.T) {
		if p, err := PlanDeleteTelling(group(t, seed{id: "row-m", parts: masterParts()}), d); err != nil || describe(p) != "[delete:row-m]" || p.Invite != nil {
			t.Errorf("ops %s, told %q, %v", describe(p), told(p.Invite), err)
		}
	})
}

// What was told is written over the rows as they are by then: an answer
// given meanwhile stays, and a meeting gone from Proton is not made again.
func TestPlanTold(t *testing.T) {
	d := inviteDefaults(t)
	s := meetingSeed()
	p, err := Plan(group(t, s), parse(t, cal(with(t, meetingBody(), nil, danSent))), d)
	if err != nil || p.Invite == nil {
		t.Fatalf("told %q, %v", told(p.Invite), err)
	}
	s.attendees = strings.Replace(guestStatuses, `"tokcat","Status":1`, `"tokcat","Status":3`, 1)
	o, after := written(t, p, d, s.row(t))
	if got, want := o.field("Attendees"), "["+bobStatus+","+strings.Replace(catStatus, "1", "3", 1)+","+danStatus()+"]"; got != want {
		t.Errorf("Attendees = %s, want cat's new answer kept: %s", got, want)
	}
	if again, err := PlanTold(groupOf(t, after), p.Invite.Body, d); err != nil || len(again.Ops) != 0 {
		t.Errorf("written already: ops %s, %v; want none", describe(again), err)
	}
	_, err = PlanTold(Group{UID: planUID}, p.Invite.Body, d)
	refusedWith(t, err, RefuseUnsupportedChange)
	// Read back as a client's body, it has lost dan's token.
	lost := parse(t, string(ical.Object(&p.Invite.Body.Master.Comp, nil)))
	if again, err := PlanTold(group(t, meetingSeed()), lost, d); err == nil {
		t.Errorf("a guest without a token: ops %s, want a fault", describe(again))
	}
}

// A guest who answered the time they were told, before the write that moves
// the meeting, keeps that answer; one who did not is asked again.
func TestPlanToldKeepsAnAnswerToTheNewTime(t *testing.T) {
	d := inviteDefaults(t)
	s := meetingSeed()
	p, err := Plan(group(t, s), parse(t, cal(with(t, meetingBody(), at(15, 11)))), d)
	if err != nil || told(p.Invite) != "update:bob,cat:time" {
		t.Fatalf("told %q, %v", told(p.Invite), err)
	}
	s.attendees = strings.Replace(guestStatuses, `"tokcat","Status":1`, `"tokcat","Status":3`, 1)
	d.Statuses = p.Invite.Statuses
	stored := s.row(t)
	w, err := PlanTold(groupOf(t, stored), p.Invite.Body, d)
	if err != nil {
		t.Fatal(err)
	}
	want := "[" + strings.Replace(bobStatus, `"Status":3`, `"Status":0`, 1) + "," + strings.Replace(catStatus, `"Status":1`, `"Status":3`, 1) + "]"
	if got := open(t, onlyUpdate(t, w, "row-m"), &stored).field("Attendees"); got != want {
		t.Errorf("Attendees = %s, want bob's answer reset and cat's new one kept: %s", got, want)
	}
}

// The write planned from the journal is the one planned from memory: tokens,
// alarms, statuses and all.
func TestPlanToldFromTheJournal(t *testing.T) {
	d := inviteDefaults(t)
	stored := meetingSeed().row(t)
	body := append(with(t, meetingBody(), at(15, 11), danSent), "BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Reminder", "TRIGGER:-PT25M", "END:VALARM")
	p, err := Plan(groupOf(t, stored), parse(t, cal(body)), d)
	if err != nil || told(p.Invite) != "update:bob,cat:time request:dan" {
		t.Fatalf("told %q, %v", told(p.Invite), err)
	}
	reloaded, err := ical.ParseJournalled(p.Invite.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	d.Statuses = p.Invite.Statuses
	var got [2]opened
	for i, in := range []ical.Incoming{p.Invite.Body, reloaded} {
		w, err := PlanTold(groupOf(t, stored), in, d)
		if err != nil {
			t.Fatal(err)
		}
		got[i] = open(t, onlyUpdate(t, w, "row-m"), &stored)
	}
	for _, name := range []string{"Attendees", "Notifications"} {
		if a, b := got[0].field(name), got[1].field(name); a != b {
			t.Errorf("%s from the journal = %s, from memory %s", name, b, a)
		}
	}
	for kind, text := range got[0].parts {
		if got[1].parts[kind] != text {
			t.Errorf("part %v from the journal:\n%s\nfrom memory:\n%s", kind, got[1].parts[kind], text)
		}
	}
	if len(got[0].parts) != len(got[1].parts) || !strings.Contains(got[1].field("Notifications"), "-PT25M") || !strings.Contains(strings.ReplaceAll(got[1].parts[ical.Attendees], "\r\n ", ""), danToken) {
		t.Errorf("the write lacks the alarm or dan's token: %s\n%s", got[1].field("Notifications"), got[1].parts[ical.Attendees])
	}
}

// The event's key goes to the added guests who have a Proton address, and to
// nobody who is there already.
func TestPlanToldGivesProtonGuestsTheKey(t *testing.T) {
	d := inviteDefaults(t)
	stored := meetingSeed().row(t)
	p, err := Plan(groupOf(t, stored), parse(t, cal(with(t, meetingBody(), nil, danSent, "ATTENDEE:mailto:eve@x.test"))), d)
	if err != nil || told(p.Invite) != "request:dan,eve" {
		t.Fatalf("told %q, %v", told(p.Invite), err)
	}
	guest := groupKeys(t).Own(meEmail)
	d.GuestKey = func(email string) *crypto.KeyRing {
		if strings.EqualFold(email, "eve@x.test") {
			return nil // not a Proton address
		}
		return guest
	}
	w, err := PlanTold(groupOf(t, stored), p.Invite.Body, d)
	if err != nil {
		t.Fatal(err)
	}
	added := onlyUpdate(t, w, "row-m").Update.Body.AddedProtonAttendees
	if len(added) != 1 || added[0].Email != "dan@x.test" {
		t.Fatalf("AddedProtonAttendees = %+v, want dan alone", added)
	}
	packet, err := base64.StdEncoding.DecodeString(added[0].AddressKeyPacket)
	if err != nil {
		t.Fatal(err)
	}
	got, err := guest.DecryptSessionKey(packet)
	if err != nil {
		t.Fatalf("the guest's key does not open the packet: %v", err)
	}
	shared, _, err := groupOf(t, stored).Rows[0].Event.SessionKeys()
	if err != nil || !bytes.Equal(got.Key, shared.Key) {
		t.Errorf("the packet does not hold the event's key (%v)", err)
	}
}

// A guest who missed an email is told with the next one of any save, of the
// meeting as it is by then; a save that sends none leaves them.
func TestPlanInviteTellsThoseNotTold(t *testing.T) {
	d := inviteDefaults(t)
	d.NotTold = []string{"Bob@x.test", "gone@x.test"}
	stored := meetingSeed().row(t)
	for name, c := range map[string]struct {
		body []string
		want string
	}{
		"a guest added":   {with(t, meetingBody(), nil, danSent), "update:bob request:dan"},
		"a guest removed": {with(t, meetingBody(), map[string]string{catServed: ""}), "cancel:cat update:bob"},
		"bob removed":     {with(t, meetingBody(), map[string]string{bobServed: ""}), "cancel:bob"},
		"a new title":     {with(t, meetingBody(), map[string]string{"SUMMARY:Standup": summaryEdit}), "update:bob,cat:title"},
		"an alarm":        {with(t, meetingBody(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}), "nobody"},
		"nothing":         {meetingBody(), "nobody"},
	} {
		p, err := Plan(groupOf(t, stored), parse(t, cal(c.body)), d)
		if err != nil || told(p.Invite) != c.want {
			t.Errorf("%s: told %q, %v; want %q", name, told(p.Invite), err, c.want)
			continue
		}
		if p.Invite != nil { // each email can be built
			for _, g := range p.Invite.Groups {
				email(t, g, d)
			}
		}
	}
}

// An occurrence changed in Proton between the emails and the write is not in
// the body told: its row stays.
func TestPlanToldKeepsUnknownOccurrences(t *testing.T) {
	d := inviteDefaults(t)
	master := seed{id: "row-m", parts: organisedParts(seriesParts("SEQUENCE:2"), bobStored, catStored), attendees: guestStatuses}
	x22 := seed{id: "row-x22", rid: rid(22), parts: organisedParts(exceptionParts(22, "SEQUENCE:2"), bobStored, catStored), attendees: guestStatuses}
	body := with(t, append(seriesBody("SEQUENCE:2"), organizerLine, bobServed, catServed), map[string]string{"SUMMARY:Standup": summaryEdit})
	p, err := Plan(group(t, master), parse(t, cal(body)), d)
	if err != nil || told(p.Invite) != "update:bob,cat:title" {
		t.Fatalf("told %q, %v", told(p.Invite), err)
	}
	stored := master.row(t)
	w, err := PlanTold(groupOf(t, stored, x22.row(t)), p.Invite.Body, d)
	if err != nil || describe(w) != "[update:row-m]" {
		t.Fatalf("ops %s, %v; want the series updated and row-x22 kept", describe(w), err)
	}
	after := open(t, w.Ops[0], &stored).asStored(t, "row-m")
	if w, err := PlanTold(groupOf(t, after, x22.row(t)), p.Invite.Body, d); err != nil || len(w.Ops) != 0 {
		t.Errorf("written already: ops %s, %v; want none", describe(w), err)
	}
}

// A guest whose line was respelt in Proton between the emails and the write
// is still one guest: one status, their answer kept.
func TestPlanToldOfARespeltGuest(t *testing.T) {
	stored := seed{id: "row-m", parts: organisedParts(masterParts(), "ATTENDEE;X-PM-TOKEN=tokbob:mailto:bob.b@gmail.com"), attendees: "[" + bobStatus + "]"}.row(t)
	body := parse(t, cal(append(masterBody(), organizerLine)))
	body.Master.Comp.Items = append(body.Master.Comp.Items, ical.Item{Prop: ical.Property{Name: "ATTENDEE", Value: "mailto:bobb@gmail.com"}.WithParam("X-PM-TOKEN", "tokbob")})
	p, err := PlanTold(groupOf(t, stored), body, inviteDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := open(t, onlyUpdate(t, p, "row-m"), &stored).field("Attendees"); got != "["+bobStatus+"]" {
		t.Errorf("Attendees = %s, want [%s]", got, bobStatus)
	}
}

// A series whose only attendee is the account, and one occurrence of it
// edited: saved the same with the switch on or off.
func TestPlanInviteOccurrenceOfOnesOwnSeries(t *testing.T) {
	self := "ATTENDEE;CN=Me;X-PM-TOKEN=tokme:mailto:" + meEmail
	sent := "ATTENDEE;CN=Me;PARTSTAT=ACCEPTED:mailto:" + meEmail
	g := group(t, seed{id: "row-m", parts: organisedParts(seriesParts("SEQUENCE:2"), self), attendees: `[{"Token":"tokme","Status":3}]`})
	in := parse(t, cal(append(seriesBody("SEQUENCE:2"), organizerLine, sent), append(exceptionBody(22, "SEQUENCE:2"), organizerLine, sent)))
	on := inviteDefaults(t)
	off := on
	off.Invites = false
	for name, d := range map[string]Defaults{"on": on, "off": off} {
		p, err := Plan(g, in, d)
		if err != nil || describe(p) != "[create]" || p.Invite != nil {
			t.Errorf("%s: ops %s, told %q, %v; want the occurrence created", name, describe(p), told(p.Invite), err)
			continue
		}
		if got := linesOf(open(t, p.Ops[0], nil).parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, []string{self}) {
			t.Errorf("%s: ATTENDEE lines %q, want the series' %q", name, got, self)
		}
	}
}

// With the switch off, every case above is planned or refused as before the
// invites existed.
func TestPlanInviteOffIsToday(t *testing.T) {
	stored := meetingSeed().row(t)
	d := planDefaults(t)
	d.Organizer = gpa.Address{ID: meAddrID, Email: meEmail, DisplayName: "Me Myself"}
	d.Canonical = func(string) string { t.Error("Canonical is read with the switch off"); return "" }
	check := func(t *testing.T, p WritePlan, err error, want string) {
		t.Helper()
		if strings.HasPrefix(want, "pcb:") {
			refusedWith(t, err, want)
			return
		}
		if err != nil || describe(p) != want || p.Invite != nil || p.Unresolved != nil {
			t.Fatalf("ops %s, told %q, Unresolved %q, %v; want %s", describe(p), told(p.Invite), p.Unresolved, err, want)
		}
	}
	for _, c := range inviteCases(t) {
		t.Run(c.name, func(t *testing.T) {
			d := d
			if !c.now.IsZero() {
				d.Now = c.now
			}
			if c.body == nil {
				p, err := PlanDeleteTelling(groupOf(t, stored), d)
				check(t, p, err, c.off)
				return
			}
			p, err := Plan(groupOf(t, stored), parse(t, cal(c.body)), d)
			check(t, p, err, c.off)
			if len(p.Ops) == 0 {
				return
			}
			// Today's row fields: the answers stay whatever changed.
			o := open(t, p.Ops[0], &stored)
			if got := o.field("Attendees") + o.field("RemovedAttendeeAddresses"); got != guestStatuses+"<absent>" {
				t.Errorf("Attendees and RemovedAttendeeAddresses = %s", got)
			}
			if got := linesOf(o.parts[ical.Attendees], "ATTENDEE"); !slices.Equal(got, []string{bobStored, catStored}) {
				t.Errorf("ATTENDEE lines %q, want them as stored", got)
			}
		})
	}
	t.Run("a new meeting", func(t *testing.T) {
		p, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), organizerLine, danSent))), d)
		check(t, p, err, RefuseAttendeeChange)
	})
	t.Run("the person alone", func(t *testing.T) {
		p, err := Plan(Group{UID: planUID}, parse(t, cal(append(masterBody(), organizerLine, "ATTENDEE:mailto:"+meEmail))), d)
		check(t, p, err, RefuseAttendeeChange)
	})
	t.Run("one occurrence deleted", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: organisedParts(seriesParts("SEQUENCE:2"), bobStored, catStored), attendees: guestStatuses})
		p, err := Plan(g, parse(t, cal(append(seriesBody("SEQUENCE:2"), organizerLine, bobServed, catServed, "EXDATE;TZID=Europe/Paris:20261129T100000"))), d)
		check(t, p, err, "[update:row-m]")
	})
}
