package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// Answers (phase 2, design §6.3): with the answers switch on and the PUT on
// a per-account URL (Defaults.Answers), the account's own PARTSTAT on an
// invitation becomes an answer (WritePlan.Answer); the rest stays as in
// phase 1.

// meLine is the account's ATTENDEE line as Thunderbird sends it back.
func meLine(partstat string) string {
	return "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=" + partstat + ":mailto:" + meEmail
}

// externalParts is an external organizer's invitation (E20 15.1): two
// attendees, the organizer itself first, then the account.
func externalParts() map[ical.PartKind]string {
	p := invitationParts()
	p[ical.Attendees] = frag("UID:"+planUID, stamp,
		"ATTENDEE;CN=Boss;X-PM-TOKEN=tokboss:mailto:"+organizerEmail,
		"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail)
	return p
}

// externalStatus are the row's attendee statuses: the organizer accepted
// (3), the account not answered yet (0).
const externalStatus = `[{"ID":"att-boss","Token":"tokboss","Status":3,"Comment":null},` +
	`{"ID":"att-me","Token":"tokme","Status":0,"Comment":null}]`

// externalInvitation is the external organizer's row: its shared key
// wrapped to the calendar key (SharedKeyPacket, no AddressKeyPacket),
// every part the organizer's.
func externalInvitation() seed {
	return seed{id: "row-m", parts: externalParts(), attendees: externalStatus, foreign: allKinds}
}

// externalBody is what Thunderbird sends back for externalInvitation with
// the account's PARTSTAT set to partstat.
func externalBody(partstat string) []string {
	return append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail,
		"ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:"+organizerEmail, meLine(partstat))
}

func answersDefaults(t *testing.T) Defaults {
	d := planDefaults(t)
	d.Answers = true
	return d
}

func planAnswer(t *testing.T, g Group, body string) WritePlan {
	t.Helper()
	in, err := ical.ParseLenient([]byte(body))
	if err != nil {
		t.Fatalf("ParseLenient: %v", err)
	}
	p, err := Plan(g, in, answersDefaults(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return p
}

// refusedFor asserts err is the *WriteRefusal code with reason.
func refusedFor(t *testing.T, err error, code, reason string) {
	t.Helper()
	refusedWith(t, err, code)
	var r *WriteRefusal
	if errors.As(err, &r) && r.Reason != reason {
		t.Errorf("reason %q, want %q", r.Reason, reason)
	}
}

// wantAnswer asserts p sends nothing through the sync call and plans an
// answer.
func wantAnswer(t *testing.T, p WritePlan) AnswerWrite {
	t.Helper()
	if len(p.Ops) != 0 || p.Created {
		t.Errorf("ops = %s (created %v), want none", describe(p), p.Created)
	}
	if p.Answer == nil {
		t.Fatal("no answer planned")
	}
	return *p.Answer
}

// parisAt is a whole hour of Europe/Paris' wall clock, as an instant.
func parisAt(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, paris)
}

func TestAnswerPlansAnswer(t *testing.T) {
	g := group(t, externalInvitation())
	if g.Rows[0].Placeholder || strings.Contains(string(g.Rows[0].Raw), "AddressKeyPacket") {
		t.Fatal("precondition: the external row opens and has no AddressKeyPacket")
	}
	for partstat, want := range map[string]mail.Answer{
		"ACCEPTED": mail.AnswerAccepted, "TENTATIVE": mail.AnswerTentative, "DECLINED": mail.AnswerDeclined, "accepted": mail.AnswerAccepted,
	} {
		t.Run(partstat, func(t *testing.T) {
			p := planAnswer(t, g, cal(externalBody(partstat)))
			if len(p.Personal) != 0 {
				t.Errorf("personal writes %v, want none: the alarms did not change", p.Personal)
			}
			a := wantAnswer(t, p)
			if a.Answer != want {
				t.Errorf("Answer = %q, want %q", a.Answer, want)
			}
			if a.MasterID != "row-m" || a.AttendeeID != "att-me" {
				t.Errorf("MasterID, AttendeeID = %q, %q; want row-m, att-me", a.MasterID, a.AttendeeID)
			}
			if a.From != meEmail || a.Organizer != organizerEmail {
				t.Errorf("From, Organizer = %q, %q; want %q, %q", a.From, a.Organizer, meEmail, organizerEmail)
			}
			if a.Previous != events.StatusNeedsAction || a.NoReply || a.Upgrade || len(a.Exceptions) != 0 {
				t.Errorf("Previous %d, NoReply %v, Upgrade %v, Exceptions %v; want 0, false, false, none", a.Previous, a.NoReply, a.Upgrade, a.Exceptions)
			}
			if a.Sequence != 2 || a.Title != "Standup" {
				t.Errorf("Sequence, Title = %d, %q; want 2, Standup", a.Sequence, a.Title)
			}
			if uid, _ := a.Event.Get("UID"); uid.Value != planUID {
				t.Errorf("Event's UID = %q", uid.Value)
			}
			if org, _ := a.Event.Get("ORGANIZER"); org.Value != "mailto:"+organizerEmail {
				t.Errorf("Event's ORGANIZER = %q, want the stored one", org.Value)
			}
			if !a.Ends.Equal(parisAt(2026, 11, 15, 11)) {
				t.Errorf("Ends = %v, want the event's end", a.Ends)
			}
		})
	}
	// Thunderbird adds a CREATED line pcb never served to the decline it
	// PUTs (live, E21 16.5): still the answer, not a refused change.
	t.Run("with Thunderbird's CREATED line", func(t *testing.T) {
		a := wantAnswer(t, planAnswer(t, g, cal(append(externalBody("DECLINED"), "CREATED:20261213T174008Z"))))
		if a.Answer != mail.AnswerDeclined {
			t.Errorf("Answer = %q, want declined", a.Answer)
		}
	})
	t.Run("answerWriteFor builds the same answer", func(t *testing.T) {
		planned := wantAnswer(t, planAnswer(t, g, cal(externalBody("DECLINED"))))
		built, err := answerWriteFor(g, mail.AnswerDeclined, meEmail, ownTest)
		if err != nil {
			t.Fatalf("answerWriteFor: %v", err)
		}
		if !reflect.DeepEqual(built, planned) {
			t.Errorf("answerWriteFor =\n%+v\nthe plan's\n%+v", built, planned)
		}
		_, err = answerWriteFor(group(t, seed{id: "row-m", parts: masterParts()}), mail.AnswerDeclined, meEmail, ownTest)
		refusedWith(t, err, RefuseUnsupportedChange)
	})
	t.Run("an alias invited", func(t *testing.T) {
		parts := externalParts()
		parts[ical.Attendees] = strings.Replace(parts[ical.Attendees], "mailto:"+meEmail, "mailto:"+aliasEmail, 1)
		body := with(t, externalBody("ACCEPTED"), map[string]string{meLine("ACCEPTED"): strings.Replace(meLine("ACCEPTED"), meEmail, aliasEmail, 1)})
		a := wantAnswer(t, planAnswer(t, group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds}), cal(body)))
		if a.From != aliasEmail || a.AttendeeID != "att-me" {
			t.Errorf("From, AttendeeID = %q, %q; want the alias's", a.From, a.AttendeeID)
		}
	})
	t.Run("an endless series has no end", func(t *testing.T) {
		parts := externalParts()
		parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:2", "SEQUENCE:2\r\nRRULE:FREQ=WEEKLY", 1)
		g := group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds})
		a := wantAnswer(t, planAnswer(t, g, cal(append(externalBody("ACCEPTED"), "RRULE:FREQ=WEEKLY"))))
		if !a.Ends.IsZero() {
			t.Errorf("Ends = %v, want zero", a.Ends)
		}
	})
}

// An invitation its organizer cancelled is not answered (live, E21 16.4: a
// decline of one sent a REPLY): the PUT from a calendar app and the MCP
// tool are refused alike, nothing sent. Proton's web app offers no answer
// on a cancelled event either.
func TestAnswerCancelledInvitationRefused(t *testing.T) {
	const reason = "the organizer cancelled this event: it cannot be answered"
	parts := externalParts()
	parts[ical.CalendarSigned] = strings.Replace(parts[ical.CalendarSigned], "STATUS:CONFIRMED", "STATUS:CANCELLED", 1)
	g := group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds})
	for _, partstat := range []string{"ACCEPTED", "TENTATIVE", "DECLINED"} {
		t.Run("a calendar app's "+partstat, func(t *testing.T) {
			body := with(t, externalBody(partstat), map[string]string{"STATUS:CONFIRMED": "STATUS:CANCELLED"})
			p, err := Plan(g, parse(t, cal(body)), answersDefaults(t))
			refusedFor(t, err, RefuseInvitation, reason)
			if p.Answer != nil {
				t.Errorf("Answer = %+v, want none", p.Answer)
			}
		})
	}
	t.Run("the agent's", func(t *testing.T) {
		_, err := answerWriteFor(g, mail.AnswerDeclined, meEmail, ownTest)
		refusedFor(t, err, RefuseInvitation, reason)
	})
	t.Run("its alarms alone still change", func(t *testing.T) {
		body := with(t, externalBody("NEEDS-ACTION"), map[string]string{"STATUS:CONFIRMED": "STATUS:CANCELLED"})
		p, err := Plan(g, parse(t, cal(body)), answersDefaults(t))
		if err != nil || p.Answer != nil {
			t.Errorf("Plan = %+v, %v; want no answer, no error", p.Answer, err)
		}
	})
}

// The upgrade step is for an auto-added row alone: a Proton organizer's
// (its key wrapped to the account's address key, AddressKeyPacket).
func TestAnswerUpgradeOnlyWithAddressKeyPacket(t *testing.T) {
	body := cal(with(t, invitationBody(), map[string]string{meLine("NEEDS-ACTION"): meLine("ACCEPTED")}))
	auto := upgradedInvitation()
	auto.invitation = true
	for name, c := range map[string]struct {
		s    seed
		want bool
	}{
		"a Proton organizer's auto-added row": {auto, true},
		"a row already upgraded":              {upgradedInvitation(), false},
	} {
		t.Run(name, func(t *testing.T) {
			a := wantAnswer(t, planAnswer(t, group(t, c.s), body))
			if a.Upgrade != c.want || a.AttendeeID != "att-me" {
				t.Errorf("Upgrade = %v (attendee %q), want %v", a.Upgrade, a.AttendeeID, c.want)
			}
		})
	}
}

// Review Focus 2: Thunderbird re-PUTs the answer the row already holds
// (an offline retry, the echo after success): nothing is planned.
func TestAnswerEqualToStoredIsNoop(t *testing.T) {
	for status, partstat := range map[int]string{3: "ACCEPTED", 1: "TENTATIVE", 2: "DECLINED", 0: "NEEDS-ACTION"} {
		t.Run(partstat, func(t *testing.T) {
			s := externalInvitation()
			s.attendees = strings.Replace(externalStatus, `"tokme","Status":0`, fmt.Sprintf(`"tokme","Status":%d`, status), 1)
			p := planAnswer(t, group(t, s), cal(with(t, externalBody(partstat), map[string]string{stamp: "DTSTAMP:20261112T083000Z"}, "X-MOZ-LASTACK:20261112T083000Z")))
			wantPersonal(t, p)
			if p.Answer != nil {
				t.Errorf("an answer equal to the row's is planned: %+v", *p.Answer)
			}
		})
	}
}

// Review Focus 5: an external organizer's row lists the organizer as an
// attendee too (E20 15.1, statuses [3, 0]): the account's attendee is the
// one whose token its own ATTENDEE line carries, wherever it stands.
func TestAnswerPicksOwnAttendeeNotOrganizer(t *testing.T) {
	for name, statuses := range map[string]string{
		"the organizer first": externalStatus,
		"the account first": `[{"ID":"att-me","Token":"tokme","Status":0,"Comment":null},` +
			`{"ID":"att-boss","Token":"tokboss","Status":3,"Comment":null}]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := externalInvitation()
			s.attendees = statuses
			a := wantAnswer(t, planAnswer(t, group(t, s), cal(externalBody("DECLINED"))))
			if a.AttendeeID != "att-me" || a.Previous != events.StatusNeedsAction || a.Answer != mail.AnswerDeclined {
				t.Errorf("AttendeeID %q, Previous %d, Answer %q; want att-me, 0, declined", a.AttendeeID, a.Previous, a.Answer)
			}
		})
	}
	t.Run("the organizer's own PARTSTAT is no answer", func(t *testing.T) {
		body := with(t, externalBody("NEEDS-ACTION"), map[string]string{
			"ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:" + organizerEmail: "ATTENDEE;CN=Boss;PARTSTAT=DECLINED:mailto:" + organizerEmail,
		})
		p := planAnswer(t, group(t, externalInvitation()), cal(body))
		wantPersonal(t, p)
		if p.Answer != nil {
			t.Errorf("the organizer's PARTSTAT planned an answer: %+v", *p.Answer)
		}
	})
}

// With the switch off (or the PUT on a compatibility URL), the account's
// PARTSTAT is ignored as in phase 1: nothing is planned, nothing refused.
func TestAnswerOffIgnored(t *testing.T) {
	g := group(t, externalInvitation())
	for _, partstat := range []string{"ACCEPTED", "DELEGATED"} {
		p := plan(t, g, cal(externalBody(partstat)))
		wantPersonal(t, p)
		if p.Answer != nil {
			t.Errorf("%s: an answer planned with the switch off", partstat)
		}
	}
	p := plan(t, g, cal(alarmTo(t, externalBody("ACCEPTED"), "-PT30M")))
	wantPersonal(t, p, [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	if p.Answer != nil {
		t.Error("an answer planned with the switch off")
	}
}

// Only ACCEPTED, TENTATIVE and DECLINED answer: any other value that
// differs from the row's is refused.
func TestAnswerNeedsActionRefused(t *testing.T) {
	const reason = "an invitation can only be accepted, declined or answered maybe"
	accepted := externalInvitation()
	accepted.attendees = strings.Replace(externalStatus, `"tokme","Status":0`, `"tokme","Status":3`, 1)
	for name, c := range map[string]struct {
		s    seed
		body []string
	}{
		"NEEDS-ACTION over an acceptance": {accepted, externalBody("NEEDS-ACTION")},
		"DELEGATED":                       {externalInvitation(), externalBody("DELEGATED")},
		"no PARTSTAT over an acceptance": {accepted, with(t, externalBody("NEEDS-ACTION"), map[string]string{
			meLine("NEEDS-ACTION"): "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT:mailto:" + meEmail,
		})},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := ical.ParseLenient([]byte(cal(c.body)))
			if err != nil {
				t.Fatal(err)
			}
			p, err := Plan(group(t, c.s), in, answersDefaults(t))
			refusedFor(t, err, RefuseInvitation, reason)
			if p.Answer != nil || len(p.Personal) != 0 {
				t.Errorf("a refused plan writes %v, %v", p.Answer, p.Personal)
			}
		})
	}
}

// organised makes a series' parts an invitation from organizerEmail to the
// account (token tokme).
func organised(parts map[ical.PartKind]string) map[ical.PartKind]string {
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:1", "SEQUENCE:1\r\nORGANIZER:mailto:"+organizerEmail, 1)
	parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail)
	return parts
}

// meOn is a row's attendee statuses: the account's attendee id, status.
func meOn(id string, status int) string {
	return fmt.Sprintf(`[{"ID":%q,"Token":"tokme","Status":%d,"Comment":null}]`, id, status)
}

// seriesInvitation is a weekly invitation (COUNT=10 from 15 November) and
// exception rows on the given days (moved to 12:00), each with the
// account's status.
func seriesInvitation(master int, exceptions map[int]int) []seed {
	out := []seed{{id: "row-m", parts: organised(seriesParts("SEQUENCE:1")), attendees: meOn("att-me", master), foreign: allKinds}}
	days := make([]int, 0, len(exceptions))
	for d := range exceptions {
		days = append(days, d)
	}
	slices.Sort(days)
	for _, d := range days {
		out = append(out, seed{id: fmt.Sprintf("row-x%d", d), rid: rid(d), parts: organised(exceptionParts(d, "SEQUENCE:1")),
			attendees: meOn(fmt.Sprintf("att-me-%d", d), exceptions[d]), foreign: allKinds})
	}
	return out
}

// seriesAnswerBody is Thunderbird's body for seriesInvitation: the master
// with PARTSTAT master, then each exception (day, PARTSTAT).
func seriesAnswerBody(master string, exceptions ...any) string {
	org := "ORGANIZER:mailto:" + organizerEmail
	vevents := [][]string{append(seriesBody("SEQUENCE:1"), org, meLine(master))}
	for i := 0; i < len(exceptions); i += 2 {
		vevents = append(vevents, append(exceptionBody(exceptions[i].(int), "SEQUENCE:1"), org, meLine(exceptions[i+1].(string))))
	}
	return cal(vevents...)
}

// occurrenceBody is a new exception of the weekly series on 22 November
// at its own time, a copy of the master but for PARTSTAT, as Thunderbird
// sends one occurrence's answer.
func occurrenceBody(partstat string) []string {
	const day = "20261122"
	return append([]string{
		"UID:" + planUID, stamp, "RECURRENCE-ID;TZID=Europe/Paris:" + day + "T100000",
		"DTSTART;TZID=Europe/Paris:" + day + "T100000", "DTEND;TZID=Europe/Paris:" + day + "T110000", "SEQUENCE:1",
		"SUMMARY:Standup", "DESCRIPTION:Daily sync", "X-MOZ-GENERATION:3", "STATUS:CONFIRMED", "TRANSP:OPAQUE",
		"ORGANIZER:mailto:" + organizerEmail, meLine(partstat),
	}, alarm15...)
}

// Answering one occurrence is refused in phase 2 (design §6.3): an
// exception row's PARTSTAT changed to something but the series' new
// answer, or a new exception that is its occurrence but for PARTSTAT.
func TestAnswerOccurrenceRefused(t *testing.T) {
	const reason = "answering one occurrence is not supported yet: answer the whole series"
	org := "ORGANIZER:mailto:" + organizerEmail
	for name, c := range map[string]struct {
		g    Group
		body string
	}{
		"an existing exception": {group(t, seriesInvitation(0, map[int]int{22: 0})...), seriesAnswerBody("NEEDS-ACTION", 22, "ACCEPTED")},
		"an existing exception answered otherwise than the series": {group(t, seriesInvitation(0, map[int]int{22: 0})...),
			seriesAnswerBody("ACCEPTED", 22, "DECLINED")},
		// The series' answer is an old one: an exception given the same is
		// still one occurrence answered, never dropped in silence (a series
		// answer resets its exceptions to 0).
		"an existing exception given the series' old answer": {group(t, seriesInvitation(3, map[int]int{22: 0})...),
			seriesAnswerBody("ACCEPTED", 22, "ACCEPTED")},
		"a new exception": {group(t, seriesInvitation(0, nil)...),
			cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")), occurrenceBody("ACCEPTED"))},
		"a new exception while the series is answered": {group(t, seriesInvitation(0, nil)...),
			cal(append(seriesBody("SEQUENCE:1"), org, meLine("ACCEPTED")), occurrenceBody("DECLINED"))},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := ical.ParseLenient([]byte(c.body))
			if err != nil {
				t.Fatal(err)
			}
			p, err := Plan(c.g, in, answersDefaults(t))
			refusedFor(t, err, RefuseInvitationOccurrence, reason)
			if p.Answer != nil {
				t.Error("a refused plan carries an answer")
			}
		})
	}
	// Anything else in a new exception is an occurrence added, as in phase
	// 1; so is a new exception with the switch off.
	for name, c := range map[string]struct {
		body string
		d    Defaults
	}{
		"a new exception moved": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTSTART;TZID=Europe/Paris:20261122T100000": "DTSTART;TZID=Europe/Paris:20261122T120000",
				"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261122T130000"})), answersDefaults(t)},
		"a new exception moved onto another occurrence": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTSTART;TZID=Europe/Paris:20261122T100000": "DTSTART;TZID=Europe/Paris:20261129T100000",
				"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261129T110000"})), answersDefaults(t)},
		"a new exception retitled": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"SUMMARY:Standup": "SUMMARY:Mine"})), answersDefaults(t)},
		"a new exception longer": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261122T113000"})), answersDefaults(t)},
		"a new exception off the rule": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"RECURRENCE-ID;TZID=Europe/Paris:20261122T100000": "RECURRENCE-ID;TZID=Europe/Paris:20261123T100000",
				"DTSTART;TZID=Europe/Paris:20261122T100000": "DTSTART;TZID=Europe/Paris:20261123T100000", "DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261123T110000"})), answersDefaults(t)},
		"a new exception, the switch off": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")), occurrenceBody("ACCEPTED")), planDefaults(t)},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := ical.ParseLenient([]byte(c.body))
			if err != nil {
				t.Fatal(err)
			}
			_, err = Plan(group(t, seriesInvitation(0, nil)...), in, c.d)
			refusedFor(t, err, RefuseInvitation, reasonInvitation)
		})
	}
}

// A series answer lists every exception row carrying the account's
// attendee, to reset (design §6.3 step 4); an exception sent with its own
// status or with the series' new answer passes.
func TestAnswerSeriesResetsExceptions(t *testing.T) {
	g := group(t, seriesInvitation(0, map[int]int{22: 0, 29: 3})...)
	a := wantAnswer(t, planAnswer(t, g, seriesAnswerBody("ACCEPTED", 22, "ACCEPTED", 29, "ACCEPTED")))
	want := []AttendeeRef{{EventID: "row-x22", AttendeeID: "att-me-22"}, {EventID: "row-x29", AttendeeID: "att-me-29", Previous: 3}}
	if !slices.Equal(a.Exceptions, want) {
		t.Errorf("Exceptions = %v, want %v", a.Exceptions, want)
	}
	if a.MasterID != "row-m" || a.AttendeeID != "att-me" || a.Sequence != 1 {
		t.Errorf("MasterID %q, AttendeeID %q, Sequence %d", a.MasterID, a.AttendeeID, a.Sequence)
	}
	// COUNT=10 weekly from 15 November: the last occurrence is 17 January.
	if !a.Ends.Equal(parisAt(2027, 1, 17, 11)) {
		t.Errorf("Ends = %v, want the last occurrence's end", a.Ends)
	}
	t.Run("exceptions sent with their own status", func(t *testing.T) {
		a := wantAnswer(t, planAnswer(t, g, seriesAnswerBody("DECLINED", 22, "NEEDS-ACTION", 29, "ACCEPTED")))
		if !slices.Equal(a.Exceptions, want) || a.Answer != mail.AnswerDeclined {
			t.Errorf("Exceptions = %v, Answer %q", a.Exceptions, a.Answer)
		}
	})
	t.Run("the series unchanged, an exception sent with the row's status", func(t *testing.T) {
		p := planAnswer(t, g, seriesAnswerBody("NEEDS-ACTION", 22, "NEEDS-ACTION", 29, "ACCEPTED"))
		wantPersonal(t, p)
		if p.Answer != nil {
			t.Error("an answer planned")
		}
	})
}

// Any other change stays refused, with an answer or not.
func TestAnswerWithSummaryChangeRefused(t *testing.T) {
	in, err := ical.ParseLenient([]byte(cal(with(t, externalBody("ACCEPTED"), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Plan(group(t, externalInvitation()), in, answersDefaults(t))
	refusedFor(t, err, RefuseInvitation, reasonInvitation)
	if p.Answer != nil {
		t.Error("a refused plan carries an answer")
	}
}

// The account's ATTENDEE carries SCHEDULE-AGENT=CLIENT (design §6.3): the
// answer is recorded only.
func TestAnswerNoReplyScheduleAgentClient(t *testing.T) {
	g := group(t, externalInvitation())
	noReply := "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED;SCHEDULE-AGENT=CLIENT:mailto:" + meEmail
	a := wantAnswer(t, planAnswer(t, g, cal(with(t, externalBody("ACCEPTED"), map[string]string{meLine("ACCEPTED"): noReply}))))
	if !a.NoReply || a.Answer != mail.AnswerAccepted {
		t.Errorf("NoReply %v, Answer %q; want true, accepted", a.NoReply, a.Answer)
	}
	t.Run("on the organizer's line only", func(t *testing.T) {
		body := with(t, externalBody("ACCEPTED"), map[string]string{
			"ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:" + organizerEmail: "ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED;SCHEDULE-AGENT=CLIENT:mailto:" + organizerEmail,
		})
		if a := wantAnswer(t, planAnswer(t, g, cal(body))); a.NoReply {
			t.Error("NoReply from the organizer's line")
		}
	})
	t.Run("SCHEDULE-AGENT=SERVER", func(t *testing.T) {
		line := strings.Replace(noReply, "CLIENT", "SERVER", 1)
		if a := wantAnswer(t, planAnswer(t, g, cal(with(t, externalBody("ACCEPTED"), map[string]string{meLine("ACCEPTED"): line})))); a.NoReply {
			t.Error("NoReply from SCHEDULE-AGENT=SERVER")
		}
	})
}

// With an answer, the client's alarms are written as sent (design §6.3).
func TestAnswerKeepsClientAlarms(t *testing.T) {
	p := planAnswer(t, group(t, externalInvitation()), cal(alarmTo(t, externalBody("TENTATIVE"), "-PT30M")))
	wantPersonal(t, p, [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	if a := wantAnswer(t, p); a.Answer != mail.AnswerTentative {
		t.Errorf("Answer = %q", a.Answer)
	}
}

// pcb answers for the account's attendee only: without an ATTENDEE line of
// its addresses carrying a token of the row, it refuses.
func TestAnswerAccountNotFoundRefused(t *testing.T) {
	const reason = "pcb cannot find the account among this invitation's attendees"
	t.Run("no ATTENDEE line of the account's addresses", func(t *testing.T) {
		parts := externalParts()
		parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Boss;X-PM-TOKEN=tokboss:mailto:"+organizerEmail,
			"ATTENDEE;CN=List;X-PM-TOKEN=tokme:mailto:team@external.test")
		g := group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds})
		_, err := answerWriteFor(g, mail.AnswerAccepted, meEmail, ownTest)
		refusedFor(t, err, RefuseInvitation, reason)
		// Its alarms still change: no answer is asked for.
		body := append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail, "ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:"+organizerEmail,
			"ATTENDEE;CN=List;PARTSTAT=NEEDS-ACTION:mailto:team@external.test")
		wantPersonal(t, planAnswer(t, g, cal(alarmTo(t, body, "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	})
	for name, c := range map[string]struct{ attendees, statuses string }{
		"the account's line without X-PM-TOKEN": {"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT:mailto:" + meEmail, externalStatus},
		"a token the row does not hold":         {"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokgone:mailto:" + meEmail, externalStatus},
	} {
		t.Run(name, func(t *testing.T) {
			parts := externalParts()
			parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Boss;X-PM-TOKEN=tokboss:mailto:"+organizerEmail, c.attendees)
			g := group(t, seed{id: "row-m", parts: parts, attendees: c.statuses, foreign: allKinds})
			in, err := ical.ParseLenient([]byte(cal(externalBody("ACCEPTED"))))
			if err != nil {
				t.Fatal(err)
			}
			p, err := Plan(g, in, answersDefaults(t))
			refusedFor(t, err, RefuseInvitation, reason)
			if p.Answer != nil {
				t.Error("a refused plan carries an answer")
			}
			_, err = answerWriteFor(g, mail.AnswerAccepted, meEmail, ownTest)
			refusedFor(t, err, RefuseInvitation, reason)
		})
	}
}

// S4: answers are planned only for a PUT on a per-account URL, the switch
// on; invitations too, never without the answers switch nor in a calendar pcb
// cannot invite from.
func TestWriteDefaultsAnswersNeedAccountURL(t *testing.T) {
	marked := WithAccountURL(context.Background())
	// A calendar pcb can write, with these permissions.
	access := func(permissions int) *calendar.Access {
		return &calendar.Access{Type: calendar.Normal, Permissions: permissions, PassphraseVerified: true, PassphraseChecked: true,
			Primary: &crypto.KeyRing{}, Signer: &crypto.KeyRing{}}
	}
	own, shared, readOnly := access(127), access(112), access(127&^calendar.PermissionWrite)
	if !shared.Writable() {
		t.Fatal("precondition: an edit share can be written")
	}
	for _, c := range []struct {
		name             string
		ctx              context.Context
		a                *calendar.Access
		on               bool
		answers, invites bool // invites: with that switch on too
	}{
		{"a compatibility URL, the switch on", context.Background(), own, true, false, false},
		{"a per-account URL, the switch on", marked, own, true, true, true},
		{"a per-account URL, the switch off", marked, own, false, false, false},
		{"a calendar shared with the account", marked, shared, true, true, false},
		{"a calendar pcb cannot write", marked, readOnly, true, true, false},
	} {
		d := writeDefaults(c.ctx, c.a, testNow, ownTest, c.on, false)
		if d.Answers != c.answers || d.Invites {
			t.Errorf("%s: Answers = %v, Invites = %v, want %v, false", c.name, d.Answers, d.Invites, c.answers)
		}
		if d := writeDefaults(c.ctx, c.a, testNow, ownTest, c.on, true); d.Answers != c.answers || d.Invites != c.invites {
			t.Errorf("%s, invites on too: Answers = %v, Invites = %v, want %v, %v", c.name, d.Answers, d.Invites, c.answers, c.invites)
		}
	}
	if viaAccountURL(context.Background()) || !viaAccountURL(marked) {
		t.Error("viaAccountURL does not read the mark")
	}
}

// Two of the account's addresses invited: each has its own line, token and
// status, and the answer is the line's that changed.

const aliasToken = "ATTENDEE;CN=Alias;X-PM-TOKEN=tokalias:mailto:" + aliasEmail

func aliasLine(partstat string) string {
	return "ATTENDEE;CN=Alias;PARTSTAT=" + partstat + ":mailto:" + aliasEmail
}

// twoOn is a row's statuses for meEmail's attendee (id) and aliasEmail's
// (id-alias).
func twoOn(id string, me, alias int) string {
	return fmt.Sprintf(`[{"ID":%q,"Token":"tokme","Status":%d,"Comment":null},{"ID":%q,"Token":"tokalias","Status":%d,"Comment":null}]`,
		id, me, id+"-alias", alias)
}

// twice adds the alias's line to the attendees part of parts, after
// meEmail's or before it.
func twice(parts map[ical.PartKind]string, aliasFirst bool) map[ical.PartKind]string {
	me := "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:" + meEmail
	lines := []string{me, aliasToken}
	if aliasFirst {
		lines = []string{aliasToken, me}
	}
	parts[ical.Attendees] = frag(append([]string{"UID:" + planUID, stamp}, lines...)...)
	return parts
}

func planErr(t *testing.T, g Group, body string, d Defaults) (WritePlan, error) {
	t.Helper()
	in, err := ical.ParseLenient([]byte(body))
	if err != nil {
		t.Fatalf("ParseLenient: %v", err)
	}
	return Plan(g, in, d)
}

func TestAnswerFromTheAddressThatChanged(t *testing.T) {
	// The account's two statuses differ (me tentative, the alias pending),
	// so that Previous tells the lines apart.
	for _, aliasFirst := range []bool{false, true} {
		g := group(t, seed{id: "row-m", parts: twice(invitationParts(), aliasFirst), attendees: twoOn("att", 1, 0), foreign: allKinds})
		body := func(me, alias string) string {
			return cal(append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail, me, alias))
		}
		for name, c := range map[string]struct {
			me, alias      string
			from, attendee string
			previous       int
			answer         mail.Answer
			noReply        bool
		}{
			"the alias's line":   {meLine("TENTATIVE"), aliasLine("ACCEPTED"), aliasEmail, "att-alias", 0, mail.AnswerAccepted, false},
			"the primary's line": {meLine("DECLINED"), aliasLine("NEEDS-ACTION"), meEmail, "att", 1, mail.AnswerDeclined, false},
			"NoReply is the changed line's": {meLine("TENTATIVE"),
				"ATTENDEE;CN=Alias;PARTSTAT=ACCEPTED;SCHEDULE-AGENT=CLIENT:mailto:" + aliasEmail, aliasEmail, "att-alias", 0, mail.AnswerAccepted, true},
			"NoReply of the unchanged line does not count": {
				"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=TENTATIVE;SCHEDULE-AGENT=CLIENT:mailto:" + meEmail,
				aliasLine("ACCEPTED"), aliasEmail, "att-alias", 0, mail.AnswerAccepted, false},
		} {
			t.Run(fmt.Sprintf("%s, alias stored first %v", name, aliasFirst), func(t *testing.T) {
				a := wantAnswer(t, planAnswer(t, g, body(c.me, c.alias)))
				if a.From != c.from || a.AttendeeID != c.attendee || a.Previous != c.previous || a.Answer != c.answer || a.NoReply != c.noReply {
					t.Errorf("From %q, AttendeeID %q, Previous %d, Answer %q, NoReply %v; want %+v", a.From, a.AttendeeID, a.Previous, a.Answer, a.NoReply, c)
				}
				// The rows read again, given the address, build the same.
				built, err := answerWriteFor(g, c.answer, strings.ToUpper(c.from), ownTest)
				if err != nil {
					t.Fatalf("answerWriteFor: %v", err)
				}
				built.NoReply = c.noReply
				if !reflect.DeepEqual(built, a) {
					t.Errorf("answerWriteFor =\n%+v\nthe plan's\n%+v", built, a)
				}
			})
		}
		t.Run(fmt.Sprintf("both to the same answer, alias stored first %v", aliasFirst), func(t *testing.T) {
			want := "att"
			if aliasFirst {
				want = "att-alias"
			}
			if a := wantAnswer(t, planAnswer(t, g, body(meLine("ACCEPTED"), aliasLine("ACCEPTED")))); a.AttendeeID != want || a.Answer != mail.AnswerAccepted {
				t.Errorf("AttendeeID %q, Answer %q; want the first line's, %q", a.AttendeeID, a.Answer, want)
			}
		})
		for name, c := range map[string]struct{ me, alias, reason string }{
			"both to different answers":     {meLine("ACCEPTED"), aliasLine("DECLINED"), "the account's addresses on this invitation have different answers: answer with one of them"},
			"DELEGATED on the alias's line": {meLine("TENTATIVE"), aliasLine("DELEGATED"), "an invitation can only be accepted, declined or answered maybe"},
			"an answer and a DELEGATED":     {meLine("ACCEPTED"), aliasLine("DELEGATED"), "an invitation can only be accepted, declined or answered maybe"},
		} {
			t.Run(fmt.Sprintf("%s, alias stored first %v", name, aliasFirst), func(t *testing.T) {
				p, err := planErr(t, g, body(c.me, c.alias), answersDefaults(t))
				refusedFor(t, err, RefuseInvitation, c.reason)
				if p.Answer != nil {
					t.Error("a refused plan carries an answer")
				}
			})
		}
		t.Run(fmt.Sprintf("neither changed, alias stored first %v", aliasFirst), func(t *testing.T) {
			if p := planAnswer(t, g, body(meLine("TENTATIVE"), aliasLine("NEEDS-ACTION"))); p.Answer != nil {
				t.Errorf("an answer planned: %+v", *p.Answer)
			}
		})
	}
}

// The same on one occurrence, whichever address's line changed; and a
// series answer resets the answering address's attendees.
func TestAnswerOccurrenceOfTheSecondAddress(t *testing.T) {
	const reason = "answering one occurrence is not supported yet: answer the whole series"
	org := "ORGANIZER:mailto:" + organizerEmail
	series := func(x ...seed) Group {
		return group(t, append([]seed{{id: "row-m", parts: twice(organised(seriesParts("SEQUENCE:1")), false), attendees: twoOn("att", 0, 0), foreign: allKinds}}, x...)...)
	}
	exception := seed{id: "row-x22", rid: rid(22), parts: twice(organised(exceptionParts(22, "SEQUENCE:1")), false), attendees: twoOn("att-x", 0, 0), foreign: allKinds}
	master := func(me, alias string) []string {
		return append(seriesBody("SEQUENCE:1"), org, meLine(me), aliasLine(alias))
	}
	moved := func(me, alias string) []string {
		return append(exceptionBody(22, "SEQUENCE:1"), org, meLine(me), aliasLine(alias))
	}
	for name, c := range map[string]struct {
		g    Group
		body string
	}{
		"an existing exception": {series(exception), cal(master("NEEDS-ACTION", "NEEDS-ACTION"), moved("NEEDS-ACTION", "ACCEPTED"))},
		"an existing exception, the other address answering the series": {series(exception),
			cal(master("ACCEPTED", "NEEDS-ACTION"), moved("NEEDS-ACTION", "ACCEPTED"))},
		"a new exception": {series(), cal(master("NEEDS-ACTION", "NEEDS-ACTION"), append(occurrenceBody("NEEDS-ACTION"), aliasLine("ACCEPTED")))},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := planErr(t, c.g, c.body, answersDefaults(t))
			refusedFor(t, err, RefuseInvitationOccurrence, reason)
		})
	}
	a := wantAnswer(t, planAnswer(t, series(exception), cal(master("NEEDS-ACTION", "ACCEPTED"), moved("NEEDS-ACTION", "ACCEPTED"))))
	if want := []AttendeeRef{{EventID: "row-x22", AttendeeID: "att-x-alias"}}; a.AttendeeID != "att-alias" || !slices.Equal(a.Exceptions, want) {
		t.Errorf("AttendeeID %q, Exceptions %v; want att-alias, %v", a.AttendeeID, a.Exceptions, want)
	}
}

// An address calendar-user-address-set advertises but whose key is not
// unlocked (Defaults.Keyless): pcb cannot send from it, and says so.
func TestAnswerFromAKeylessAddressRefused(t *testing.T) {
	const keyless = "locked@pcb.test"
	parts := invitationParts()
	parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Me;X-PM-TOKEN=tokme:mailto:"+keyless)
	g := group(t, seed{id: "row-m", parts: parts, attendees: meStatus, foreign: allKinds})
	body := func(partstat string) []string {
		return append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail, "ATTENDEE;CN=Me;PARTSTAT="+partstat+":mailto:"+keyless)
	}
	d := answersDefaults(t)
	d.Keyless = func(email string) bool { return strings.EqualFold(email, keyless) }
	p, err := planErr(t, g, cal(body("ACCEPTED")), d)
	refusedFor(t, err, RefuseInvitation, "pcb cannot send from the invited address: its key is not unlocked")
	if p.Answer != nil {
		t.Error("a refused plan carries an answer")
	}
	// Nothing answered: its alarms still change.
	p, err = planErr(t, g, cal(alarmTo(t, body("NEEDS-ACTION"), "-PT30M")), d)
	if err != nil {
		t.Fatal(err)
	}
	wantPersonal(t, p, [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	// The login address is the account's (Own) even with no key unlocked.
	d = answersDefaults(t)
	d.Keyless = func(email string) bool { return strings.EqualFold(email, meEmail) }
	_, err = planErr(t, group(t, externalInvitation()), cal(externalBody("ACCEPTED")), d)
	refusedFor(t, err, RefuseInvitation, "pcb cannot send from the invited address: its key is not unlocked")
}

func TestKeylessAddresses(t *testing.T) {
	own := map[string]*crypto.KeyRing{"open@pcb.test": nil}
	got := keylessAddresses([]gpa.Address{
		{Email: "Open@pcb.test", Status: gpa.AddressStatusEnabled},
		{Email: "Locked@pcb.test", Status: gpa.AddressStatusEnabled},
		{Email: "off@pcb.test", Status: gpa.AddressStatusDisabled},
	}, own, "Login@pcb.test")
	for email, want := range map[string]bool{
		"open@pcb.test": false, "locked@PCB.test": true, "off@pcb.test": false, "login@pcb.test": true, "boss@external.test": false, "": false,
	} {
		if got(email) != want {
			t.Errorf("keyless(%q) = %v, want %v", email, !want, want)
		}
	}
	if keylessAddresses(nil, own, "open@pcb.test")("open@pcb.test") {
		t.Error("a login address with its key unlocked is keyless")
	}
}

// Occurrences longer than their interval overlap: the earlier ones still
// running do not hide the one answered.
func TestAnswerOccurrenceOfOverlappingSeries(t *testing.T) {
	org := "ORGANIZER:mailto:" + organizerEmail
	long := func(lines []string) []string {
		return with(t, lines, map[string]string{
			"DTEND;TZID=Europe/Paris:20261115T110000": "DTEND;TZID=Europe/Paris:20261118T100000", "RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=DAILY;COUNT=10"})
	}
	parts := organised(seriesParts("SEQUENCE:1"))
	parts[ical.SharedSigned] = strings.NewReplacer("DTEND;TZID=Europe/Paris:20261115T110000", "DTEND;TZID=Europe/Paris:20261118T100000",
		"FREQ=WEEKLY", "FREQ=DAILY").Replace(parts[ical.SharedSigned])
	one := with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261125T100000"})
	_, err := planErr(t, group(t, seed{id: "row-m", parts: parts, attendees: meStatus, foreign: allKinds}),
		cal(long(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION"))), one), answersDefaults(t))
	refusedWith(t, err, RefuseInvitationOccurrence)
}

// The refusals only a caller other than a PUT can meet.
func TestAnswerWriteForRefusals(t *testing.T) {
	t.Run("no ORGANIZER", func(t *testing.T) {
		// An auto-added row (AddressKeyPacket) is an invitation whatever
		// its parts say.
		parts := invitationParts()
		parts[ical.SharedSigned] = masterParts()[ical.SharedSigned]
		g := group(t, seed{id: "row-m", parts: parts, attendees: meStatus, foreign: allKinds, invitation: true})
		_, err := answerWriteFor(g, mail.AnswerAccepted, meEmail, ownTest)
		refusedFor(t, err, RefuseInvitation, "pcb cannot find this invitation's organizer")
	})
	t.Run("no master row", func(t *testing.T) {
		_, err := answerWriteFor(group(t, seriesInvitation(0, map[int]int{22: 0})[1:]...), mail.AnswerAccepted, meEmail, ownTest)
		refusedFor(t, err, RefuseInvitationOccurrence, "answering one occurrence is not supported yet: answer the whole series")
	})
	t.Run("an address not invited", func(t *testing.T) {
		_, err := answerWriteFor(group(t, externalInvitation()), mail.AnswerAccepted, aliasEmail, ownTest)
		refusedFor(t, err, RefuseInvitation, "pcb cannot find the account among this invitation's attendees")
	})
	t.Run("another attendee's address", func(t *testing.T) {
		_, err := answerWriteFor(group(t, externalInvitation()), mail.AnswerAccepted, organizerEmail, ownTest)
		refusedFor(t, err, RefuseInvitation, "pcb cannot find the account among this invitation's attendees")
	})
}

// An agent's answer leaves from the account's first address, in the order
// of the master row's ATTENDEE lines, that pcb can send from (answerFrom):
// the invited one, an alias included, never the primary by default.
func TestAnswerFromChoosesTheInvitedAddress(t *testing.T) {
	none := func(string) bool { return false }
	for _, aliasFirst := range []bool{false, true} {
		g := group(t, seed{id: "row-m", parts: twice(invitationParts(), aliasFirst), attendees: twoOn("att", 0, 2), foreign: allKinds})
		want := meEmail
		if aliasFirst {
			want = aliasEmail
		}
		if got, err := answerFrom(g, ownTest, none); err != nil || got != want {
			t.Errorf("alias first %v: from %q, %v; want %s", aliasFirst, got, err, want)
		}
		// The first line's address cannot be signed for: the next one answers.
		keyless := func(email string) bool { return strings.EqualFold(email, want) }
		other := map[string]string{meEmail: aliasEmail, aliasEmail: meEmail}[want]
		if got, err := answerFrom(g, ownTest, keyless); err != nil || got != other {
			t.Errorf("alias first %v, %s keyless: from %q, %v; want %s", aliasFirst, want, got, err, other)
		}
	}
	t.Run("only a keyless address", func(t *testing.T) {
		keyless := func(email string) bool { return strings.EqualFold(email, meEmail) }
		_, err := answerFrom(group(t, externalInvitation()), ownTest, keyless)
		refusedFor(t, err, RefuseInvitation, "pcb cannot send from the invited address: its key is not unlocked")
	})
	t.Run("no address of the account", func(t *testing.T) {
		parts := invitationParts()
		parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Other;X-PM-TOKEN=tokme:mailto:"+strangerEmail)
		_, err := answerFrom(group(t, seed{id: "row-m", parts: parts, attendees: meStatus, foreign: allKinds}), ownTest, none)
		refusedFor(t, err, RefuseInvitation, "pcb cannot find the account among this invitation's attendees")
	})
	t.Run("not an invitation", func(t *testing.T) {
		_, err := answerFrom(group(t, seed{id: "row-m", parts: masterParts()}), ownTest, none)
		refusedFor(t, err, RefuseInvitation, "the event is not an invitation")
	})
	t.Run("no master row", func(t *testing.T) {
		_, err := answerFrom(group(t, seriesInvitation(0, map[int]int{22: 0})[1:]...), ownTest, none)
		refusedFor(t, err, RefuseInvitationOccurrence, "answering one occurrence is not supported yet: answer the whole series")
	})
}
