package ical

import (
	"reflect"
	"strings"
	"testing"
)

// A body to write goes through a journal whole: the guests' tokens, which
// ParseWrite drops, and the alarms, which Object leaves out, are there again.
func TestJournalledBodyKeepsTokensAndAlarms(t *testing.T) {
	in := mustParseWrite(t, wcal(
		on("20261105", "RRULE:FREQ=WEEKLY", "SEQUENCE:3", `DESCRIPTION:one\, two`, "ORGANIZER;CN=Me:mailto:me@proton.local",
			"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM", "BEGIN:VALARM", "ACTION:EMAIL", "TRIGGER:-PT1H", "END:VALARM"),
		exception("20261112T100000", "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT5M", "END:VALARM"),
	))
	guest := Property{Name: "ATTENDEE", Params: `;CN="Doe, Jane";ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=abc123;SCHEDULE-AGENT=NONE`, Value: "mailto:jane@example.org"}
	in.Master.Comp.add(guest)
	in.Notes = nil

	raw := in.Bytes()
	got, err := ParseJournalled(raw)
	if err != nil {
		t.Fatalf("ParseJournalled: %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Errorf("the body read back is not the one written:\ngot  %+v\nwant %+v", got, in)
	}
	if len(got.Master.Alarms) != 2 || len(got.Exceptions) != 1 {
		t.Errorf("%d alarms, %d exceptions; want 2 and 1", len(got.Master.Alarms), len(got.Exceptions))
	}
	// Only the journal's own body keeps them: a client's never does.
	client, err := ParseWrite(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := client.Master.Comp.Get("ATTENDEE"); strings.Contains(p.Params, "X-PM-TOKEN") {
		t.Errorf("ParseWrite kept a client's token: %s", p.Params)
	}
	if _, err := ParseJournalled([]byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")); err == nil {
		t.Error("a body without an event was read")
	}
}

func TestScheduleStatus(t *testing.T) {
	ev := vevent(t, "UID:u1", "ORGANIZER;SCHEDULE-STATUS=1.1:mailto:me@proton.local",
		"ATTENDEE;CN=Bob;SCHEDULE-STATUS=2.0:MAILTO:Bob@example.org", "ATTENDEE:mailto:cat@example.org")
	ScheduleStatus(&ev, "5.1", func(address string) bool { return strings.EqualFold(address, "bob@example.org") })
	var got []string
	for _, p := range ev.Props() {
		got = append(got, p.Line())
	}
	want := []string{"UID:u1", "ORGANIZER;SCHEDULE-STATUS=1.1:mailto:me@proton.local",
		"ATTENDEE;CN=Bob;SCHEDULE-STATUS=5.1:MAILTO:Bob@example.org", "ATTENDEE:mailto:cat@example.org"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
