package mail_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

var now = time.Date(2026, 12, 9, 14, 30, 5, 0, time.UTC)

func vevent(t *testing.T, lines ...string) ical.Component {
	t.Helper()
	text := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	comps, err := ical.Parse([]byte(text))
	if err != nil || len(comps) != 1 {
		t.Fatalf("parse: %d components, %v", len(comps), err)
	}
	return *comps[0].Items[0].Comp
}

func timed(t *testing.T) ical.Component {
	return vevent(t, "UID:u1@x", "DTSTAMP:20260101T000000Z", "DTSTART;TZID=Europe/Paris:20261209T090000",
		"DTEND;TZID=Europe/Paris:20261209T100000", "SUMMARY:Planning\\, weekly", "LOCATION:Room 1",
		"ORGANIZER;CN=Olive:mailto:olive@x", "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@x",
		"ATTENDEE:mailto:other@x", "DESCRIPTION:secret", "X-OTHER:1")
}

func parse(t *testing.T, ics []byte) (cal, ev ical.Component) {
	t.Helper()
	comps, err := ical.Parse(ics)
	if err != nil || len(comps) != 1 {
		t.Fatalf("the ICS does not parse: %v", err)
	}
	cal = comps[0]
	subs := cal.Subs("VEVENT")
	if len(subs) != 1 {
		t.Fatalf("%d VEVENTs, want 1", len(subs))
	}
	return cal, subs[0]
}

func TestAnswerStatusUsesEventsConstants(t *testing.T) {
	t.Parallel()
	for a, want := range map[mail.Answer]int{
		mail.AnswerAccepted: events.StatusAccepted, mail.AnswerTentative: events.StatusTentative, mail.AnswerDeclined: events.StatusDeclined,
	} {
		if got := a.Status(); got != want {
			t.Errorf("%s.Status() = %d, want %d", a, got, want)
		}
	}
	for a, want := range map[mail.Answer]string{mail.AnswerAccepted: "ACCEPTED", mail.AnswerTentative: "TENTATIVE", mail.AnswerDeclined: "DECLINED"} {
		if got := a.PartStat(); got != want {
			t.Errorf("%s.PartStat() = %q, want %q", a, got, want)
		}
	}
}

func TestReplyICSHasOneAttendeeWithPartstat(t *testing.T) {
	t.Parallel()
	m, err := mail.BuildReply(mail.Reply{From: "me@x", To: "olive@x", Answer: mail.AnswerAccepted, Event: timed(t), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	cal, ev := parse(t, m.ICS)
	for name, want := range map[string]string{"METHOD": "REPLY", "PRODID": "-//pcb//proton-calendar-bridge//EN", "VERSION": "2.0", "CALSCALE": "GREGORIAN"} {
		if p, ok := cal.Get(name); !ok || p.Value != want {
			t.Errorf("%s = %q (present %v), want %q", name, p.Value, ok, want)
		}
	}
	if first := cal.Props()[0]; first.Name != "METHOD" {
		t.Errorf("first calendar property is %s, want METHOD", first.Name)
	}
	var atts []ical.Property
	for _, p := range ev.Props() {
		if p.Name == "ATTENDEE" {
			atts = append(atts, p)
		}
	}
	if len(atts) != 1 || atts[0].Params != ";PARTSTAT=ACCEPTED" || atts[0].Value != "mailto:me@x" {
		t.Errorf("attendees = %+v, want exactly ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@x", atts)
	}
	src := timed(t)
	for _, name := range []string{"UID", "ORGANIZER", "DTSTART", "DTEND", "SUMMARY", "LOCATION"} {
		want, _ := src.Get(name)
		if got, _ := ev.Get(name); got != want {
			t.Errorf("%s = %+v, want %+v as stored", name, got, want)
		}
	}
	if p, _ := ev.Get("DTSTAMP"); p.Value != "20261209T143005Z" {
		t.Errorf("DTSTAMP = %q, want Now in UTC", p.Value)
	}
	for _, name := range []string{"DESCRIPTION", "X-OTHER", "COMMENT", "X-PM-PROTON-REPLY"} {
		if _, ok := ev.Get(name); ok {
			t.Errorf("the REPLY carries %s, want it left out", name)
		}
	}
	if !strings.Contains(string(m.ICS), "\r\n") || strings.Contains(strings.ReplaceAll(string(m.ICS), "\r\n", ""), "\n") {
		t.Error("the ICS is not CRLF throughout")
	}
	if strings.Contains(string(m.ICS), "VTIMEZONE") {
		t.Error("the ICS carries a VTIMEZONE, want TZID kept alone")
	}
}

func TestReplyProtonOrganizerFlag(t *testing.T) {
	t.Parallel()
	for _, proton := range []bool{false, true} {
		m, err := mail.BuildReply(mail.Reply{From: "me@x", To: "olive@x", Answer: mail.AnswerDeclined, ProtonOrganizer: proton, Event: timed(t), Now: now})
		if err != nil {
			t.Fatal(err)
		}
		_, ev := parse(t, m.ICS)
		p, ok := ev.Get("X-PM-PROTON-REPLY")
		if ok != proton || (ok && p.Value != "true") {
			t.Errorf("ProtonOrganizer %v: X-PM-PROTON-REPLY = %q (present %v)", proton, p.Value, ok)
		}
	}
}

func TestReplyCopiesSeriesLines(t *testing.T) {
	t.Parallel()
	src := vevent(t, "UID:s@x", "DTSTART;TZID=Europe/Paris:20261209T090000", "DTEND;TZID=Europe/Paris:20261209T100000",
		"RRULE:FREQ=WEEKLY;BYDAY=WE", "EXDATE;TZID=Europe/Paris:20261216T090000,20261223T090000",
		"EXDATE;TZID=Europe/Paris:20261230T090000", "SEQUENCE:2", "SUMMARY:S", "ORGANIZER:mailto:o@x")
	m, err := mail.BuildReply(mail.Reply{From: "me@x", To: "olive@x", Answer: mail.AnswerTentative, Event: src, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	_, ev := parse(t, m.ICS)
	var got []string
	for _, p := range ev.Props() {
		switch p.Name {
		case "RRULE", "EXDATE", "SEQUENCE":
			got = append(got, p.Line())
		}
	}
	want := []string{"RRULE:FREQ=WEEKLY;BYDAY=WE", "EXDATE;TZID=Europe/Paris:20261216T090000,20261223T090000", "EXDATE;TZID=Europe/Paris:20261230T090000", "SEQUENCE:2"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("series lines = %q, want %q", got, want)
	}

	rec := vevent(t, "UID:s@x", "RECURRENCE-ID;TZID=Europe/Paris:20261216T090000", "DTSTART;TZID=Europe/Paris:20261216T100000",
		"DTEND;TZID=Europe/Paris:20261216T110000", "SUMMARY:S")
	m, err = mail.BuildReply(mail.Reply{From: "me@x", To: "olive@x", Answer: mail.AnswerAccepted, Event: rec, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	_, ev = parse(t, m.ICS)
	if p, _ := ev.Get("RECURRENCE-ID"); p.Line() != "RECURRENCE-ID;TZID=Europe/Paris:20261216T090000" {
		t.Errorf("RECURRENCE-ID = %q", p.Line())
	}
}

func TestReplyCopy(t *testing.T) {
	t.Parallel()
	allDay := vevent(t, "UID:d@x", "DTSTART;VALUE=DATE:20261209", "DTEND;VALUE=DATE:20261210", "SUMMARY:Holiday")
	utc := vevent(t, "UID:z@x", "DTSTART:20261209T080000Z", "DTEND:20261209T090000Z", "SUMMARY:Call")
	tests := []struct {
		name            string
		ev              ical.Component
		answer          mail.Answer
		comment         string
		subject, body   string
		commentInICS    string
		commentInICSSet bool
	}{
		{"accepted timed", timed(t), mail.AnswerAccepted, "", "Accepted: Planning, weekly",
			"me@x has accepted: Planning, weekly, Wed 9 Dec 2026 09:00 (Europe/Paris)", "", false},
		{"tentative timed with comment", timed(t), mail.AnswerTentative, "Maybe late\nsorry", "Tentatively accepted: Planning, weekly",
			"me@x has tentatively accepted: Planning, weekly, Wed 9 Dec 2026 09:00 (Europe/Paris)\n\nMaybe late\nsorry", `Maybe late\nsorry`, true},
		{"declined all-day", allDay, mail.AnswerDeclined, "", "Declined: Holiday",
			"me@x has declined: Holiday, Wed 9 Dec 2026", "", false},
		{"accepted all-day with comment", allDay, mail.AnswerAccepted, "See you", "Accepted: Holiday",
			"me@x has accepted: Holiday, Wed 9 Dec 2026\n\nSee you", "See you", true},
		{"declined UTC", utc, mail.AnswerDeclined, "", "Declined: Call", "me@x has declined: Call, Wed 9 Dec 2026 08:00 (UTC)", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := mail.BuildReply(mail.Reply{From: "me@x", To: "olive@x", Answer: tc.answer, Comment: tc.comment, Event: tc.ev, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if m.Subject != tc.subject {
				t.Errorf("Subject = %q, want %q", m.Subject, tc.subject)
			}
			if m.Body != tc.body {
				t.Errorf("Body = %q, want %q", m.Body, tc.body)
			}
			_, ev := parse(t, m.ICS)
			c, ok := ev.Get("COMMENT")
			if ok != tc.commentInICSSet || c.Value != tc.commentInICS {
				t.Errorf("COMMENT = %q (present %v), want %q (present %v)", c.Value, ok, tc.commentInICS, tc.commentInICSSet)
			}
		})
	}
}

func TestReplyRefusals(t *testing.T) {
	t.Parallel()
	good := mail.Reply{From: "me@x", To: "olive@x", Answer: mail.AnswerAccepted, Event: timed(t), Now: now}
	bad := map[string]func(*mail.Reply){
		"unknown answer": func(r *mail.Reply) { r.Answer = "maybe" },
		"empty From":     func(r *mail.Reply) { r.From = "" },
		"header From":    func(r *mail.Reply) { r.From = "me@x\r\nBcc: z@x" },
		"empty To":       func(r *mail.Reply) { r.To = "" },
		"header To":      func(r *mail.Reply) { r.To = "olive@x\r\nBcc: z@x" },
		"no UID":         func(r *mail.Reply) { r.Event = vevent(t, "SUMMARY:x") },
	}
	for name, mut := range bad {
		r := good
		mut(&r)
		if _, err := mail.BuildReply(r); err == nil {
			t.Errorf("%s: nil error", name)
		}
	}
}

// An escaped newline in SUMMARY must not reach the Subject or the first
// line of the body as a line break.
func TestReplyKeepsHeaderOnOneLine(t *testing.T) {
	t.Parallel()
	for _, summary := range []string{`Plan\nBcc: z@x`, `Plan\r\nBcc: z@x`} {
		ev := vevent(t, "UID:n@x", "DTSTART:20261209T080000Z", "SUMMARY:"+summary)
		m, err := mail.BuildReply(mail.Reply{From: "me@x", To: "olive@x", Answer: mail.AnswerAccepted, Event: ev, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsAny(m.Subject, "\r\n") {
			t.Errorf("Subject %q holds a line break", m.Subject)
		}
		if first, _, _ := strings.Cut(m.Body, "\n"); !strings.HasSuffix(first, "(UTC)") {
			t.Errorf("Body's first line %q is cut by a line break", first)
		}
	}
}
