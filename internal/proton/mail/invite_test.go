package mail_test

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// meeting is a stored meeting holding every property a REQUEST keeps and
// lines no guest may see: an alarm, client lines, pcb's own.
func meeting(t *testing.T) ical.Component {
	t.Helper()
	return vevent(t,
		"UID:k1@pcb.test",
		"DTSTAMP:20260101T000000Z",
		"DTSTART;TZID=Europe/Paris:20261209T090000",
		"DTEND;TZID=Europe/Paris:20261209T100000",
		"RRULE:FREQ=WEEKLY;COUNT=5",
		"RDATE;TZID=Europe/Paris:20261231T090000",
		"EXDATE;TZID=Europe/Paris:20261216T090000",
		"SEQUENCE:2",
		"SUMMARY:Kick-off",
		"LOCATION:Room 1",
		`DESCRIPTION:Agenda\, first draft`,
		"STATUS:CONFIRMED",
		"URL:https://example.org/k1",
		"ORGANIZER;CN=Olive;SCHEDULE-AGENT=CLIENT:mailto:olive@example.org",
		"ATTENDEE;CN=Bob;PARTSTAT=NEEDS-ACTION;SCHEDULE-AGENT=CLIENT:mailto:bob@example.org",
		"X-PM-CONFERENCE-ID:conf-1",
		"X-PM-CONFERENCE-URL:https://meet.example.org/conf-1",
		"X-PM-SHARED-EVENT-ID:old-shared",
		"X-PM-SESSION-KEY:b2xk",
		"X-MOZ-GENERATION:3",
		"X-APPLE-TRAVEL-ADVISORY:1",
		"COLOR:red",
		"TRANSP:OPAQUE",
		"CREATED:20260101T000000Z",
		"COMMENT:client note",
		"BEGIN:VALARM", "TRIGGER:-PT15M", "ACTION:DISPLAY", "DESCRIPTION:soon", "END:VALARM",
	)
}

// rows are events as rows of one meeting, each with shared event ID
// shared-1 and no session key.
func rows(events ...ical.Component) []mail.InviteEvent {
	var out []mail.InviteEvent
	for _, e := range events {
		out = append(out, mail.InviteEvent{Event: e, SharedEventID: "shared-1"})
	}
	return out
}

func newInvite(kind mail.InviteKind, events ...ical.Component) mail.Invite {
	return mail.Invite{
		Kind: kind, From: "olive@example.org", FromName: "Olive Organizer",
		Events: rows(events...), Now: now,
	}
}

func build(t *testing.T, in mail.Invite) mail.Message {
	t.Helper()
	m, err := mail.BuildInvite(in)
	if err != nil {
		t.Fatalf("BuildInvite: %v", err)
	}
	return m
}

// decoded is the ICS's VCALENDAR and its VEVENTs, in order.
func decoded(t *testing.T, ics []byte) (cal ical.Component, evs []ical.Component) {
	t.Helper()
	comps, err := ical.Parse(ics)
	if err != nil || len(comps) != 1 {
		t.Fatalf("the ICS does not parse as one VCALENDAR: %v", err)
	}
	return comps[0], comps[0].Subs("VEVENT")
}

// names are the property names of c, sorted.
func names(c ical.Component) []string {
	var out []string
	for _, p := range c.Props() {
		out = append(out, p.Name)
	}
	slices.Sort(out)
	return out
}

func all(c ical.Component, name string) []ical.Property {
	var out []ical.Property
	for _, p := range c.Props() {
		if strings.EqualFold(p.Name, name) {
			out = append(out, p)
		}
	}
	return out
}

func sorted(s ...string) []string { slices.Sort(s); return s }

func TestInviteRequestKeepsOnlyListedProperties(t *testing.T) {
	t.Parallel()
	src := meeting(t)
	m := build(t, newInvite(mail.KindInvitation, src))
	if m.Method != "REQUEST" {
		t.Errorf("Method = %q, want REQUEST", m.Method)
	}
	cal, evs := decoded(t, m.ICS)
	for name, want := range map[string]string{"METHOD": "REQUEST", "PRODID": "-//pcb//proton-calendar-bridge//EN", "VERSION": "2.0", "CALSCALE": "GREGORIAN"} {
		if p, ok := cal.Get(name); !ok || p.Value != want {
			t.Errorf("VCALENDAR %s = %q (present %v), want %q", name, p.Value, ok, want)
		}
	}
	if len(evs) != 1 {
		t.Fatalf("%d VEVENTs, want 1", len(evs))
	}
	ev := evs[0]
	want := sorted("UID", "DTSTART", "DTEND", "RRULE", "RDATE", "EXDATE", "SEQUENCE", "DTSTAMP", "SUMMARY",
		"LOCATION", "DESCRIPTION", "STATUS", "URL", "ORGANIZER", "ATTENDEE", "X-PM-CONFERENCE-ID",
		"X-PM-CONFERENCE-URL", "X-PM-SHARED-EVENT-ID")
	if got := names(ev); !slices.Equal(got, want) {
		t.Errorf("VEVENT properties = %v, want %v", got, want)
	}
	for _, it := range ev.Items {
		if it.Comp != nil {
			t.Errorf("the VEVENT holds a %s, want no nested component", it.Comp.Name)
		}
	}
	for _, name := range []string{"UID", "DTSTART", "DTEND", "RRULE", "RDATE", "EXDATE", "SEQUENCE", "SUMMARY",
		"LOCATION", "DESCRIPTION", "STATUS", "URL", "X-PM-CONFERENCE-ID", "X-PM-CONFERENCE-URL"} {
		w, _ := src.Get(name)
		if g, _ := ev.Get(name); g != w {
			t.Errorf("%s = %q, want %q as stored", name, g.Line(), w.Line())
		}
	}
	if p, _ := ev.Get("DTSTAMP"); p.Line() != "DTSTAMP:20261209T143005Z" {
		t.Errorf("DTSTAMP = %q, want Now in UTC", p.Line())
	}
	if ps := all(ev, "X-PM-SHARED-EVENT-ID"); len(ps) != 1 || ps[0].Line() != "X-PM-SHARED-EVENT-ID:shared-1" {
		t.Errorf("X-PM-SHARED-EVENT-ID lines = %+v, want one, shared-1", ps)
	}
	// RFC 6638 §7.1: SCHEDULE-AGENT is CalDAV's, never in an iTIP message.
	if p, _ := ev.Get("ORGANIZER"); p.Line() != "ORGANIZER;CN=Olive:mailto:olive@example.org" {
		t.Errorf("ORGANIZER = %q, want it as stored without SCHEDULE-AGENT", p.Line())
	}

	dur := vevent(t, "UID:d@pcb.test", "DTSTART:20261209T080000Z", "DURATION:PT1H", "SUMMARY:D",
		"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	_, evs = decoded(t, build(t, newInvite(mail.KindUpdate, dur)).ICS)
	if p, ok := evs[0].Get("DURATION"); !ok || p.Value != "PT1H" {
		t.Errorf("DURATION = %q (present %v), want PT1H kept", p.Value, ok)
	}
}

func TestInviteRequestAttendeesHaveRSVPAndToken(t *testing.T) {
	t.Parallel()
	ev := vevent(t, `UID:k\,2@pcb.test`, "DTSTART:20261209T080000Z", "SUMMARY:S", "ORGANIZER:mailto:olive@example.org",
		"ATTENDEE;CN=Bob:mailto:bob@example.org",
		"ATTENDEE;RSVP=FALSE;X-PM-TOKEN=kept;CN=Carol:mailto:carol@example.org",
		"ATTENDEE;SCHEDULE-AGENT=CLIENT;SCHEDULE-STATUS=1.2;PARTSTAT=ACCEPTED:MAILTO:Dan@Example.org")
	_, evs := decoded(t, build(t, newInvite(mail.KindInvitation, ev)).ICS)
	atts := all(evs[0], "ATTENDEE")
	if len(atts) != 3 {
		t.Fatalf("%d ATTENDEE lines, want 3", len(atts))
	}
	uid := "k,2@pcb.test" // the UID as Proton stores it, unescaped
	want := []string{
		"ATTENDEE;CN=Bob;RSVP=TRUE;X-PM-TOKEN=" + mail.AttendeeToken(uid, "bob@example.org") + ":mailto:bob@example.org",
		"ATTENDEE;RSVP=TRUE;X-PM-TOKEN=kept;CN=Carol:mailto:carol@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED;RSVP=TRUE;X-PM-TOKEN=" + mail.AttendeeToken(uid, "dan@example.org") + ":MAILTO:Dan@Example.org",
	}
	for i, p := range atts {
		if p.Line() != want[i] {
			t.Errorf("ATTENDEE %d = %q, want %q", i, p.Line(), want[i])
		}
	}
	// printf %s 'k,2@pcb.testbob@example.org' | sha1sum
	if tok, _ := atts[0].Param("X-PM-TOKEN"); tok != "bbb914e17021331003aeb12e292fb5a3d07e5f55" {
		t.Errorf("Bob's token %s, want the SHA-1 of the unescaped UID and his address", tok)
	}
}

// ATTENDEE and ORGANIZER reach guests with the parameters design §7.3
// lists only: a client's own (X-*, EMAIL, X-NUM-GUESTS, SENT-BY,
// SCHEDULE-*) never do. Other properties keep theirs.
func TestInviteRequestKeepsOnlyListedParameters(t *testing.T) {
	t.Parallel()
	ev := vevent(t, "UID:p@pcb.test", "DTSTART;TZID=Europe/Paris:20261209T090000", "SUMMARY;LANGUAGE=fr:Réunion",
		`DESCRIPTION;ALTREP="cid:x":Notes`,
		`ORGANIZER;CN=Olive;SENT-BY="mailto:assistant@example.org";X-FOO=bar:mailto:olive@example.org`,
		"ATTENDEE;CUTYPE=INDIVIDUAL;ROLE=REQ-PARTICIPANT;PARTSTAT=TENTATIVE;CN=Bob;X-NUM-GUESTS=2;EMAIL=bob@example.org;"+
			"X-FOO=bar;RSVP=FALSE;X-PM-TOKEN=tok;SCHEDULE-STATUS=1.2:mailto:bob@example.org")
	_, evs := decoded(t, build(t, newInvite(mail.KindInvitation, ev)).ICS)
	for name, want := range map[string]string{
		"ORGANIZER":   "ORGANIZER;CN=Olive:mailto:olive@example.org",
		"ATTENDEE":    "ATTENDEE;CUTYPE=INDIVIDUAL;ROLE=REQ-PARTICIPANT;PARTSTAT=TENTATIVE;CN=Bob;RSVP=TRUE;X-PM-TOKEN=tok:mailto:bob@example.org",
		"DTSTART":     "DTSTART;TZID=Europe/Paris:20261209T090000",
		"SUMMARY":     "SUMMARY;LANGUAGE=fr:Réunion",
		"DESCRIPTION": `DESCRIPTION;ALTREP="cid:x":Notes`,
	} {
		if p, _ := evs[0].Get(name); p.Line() != want {
			t.Errorf("%s = %q, want %q", name, p.Line(), want)
		}
	}
}

func TestInviteSessionKeyOnlyWhenGiven(t *testing.T) {
	t.Parallel()
	in := newInvite(mail.KindInvitation, meeting(t))
	_, evs := decoded(t, build(t, in).ICS)
	if p, ok := evs[0].Get("X-PM-SESSION-KEY"); ok {
		t.Errorf("no session key given, the REQUEST carries %q", p.Line())
	}
	in.Events[0].SessionKey = []byte{}
	if got := string(build(t, in).ICS); strings.Contains(got, "X-PM-SESSION-KEY") {
		t.Errorf("an empty session key is written:\n%s", got)
	}
	in.Events[0].SessionKey = []byte{1, 2, 3}
	_, evs = decoded(t, build(t, in).ICS)
	if ps := all(evs[0], "X-PM-SESSION-KEY"); len(ps) != 1 || ps[0].Line() != "X-PM-SESSION-KEY:AQID" {
		t.Errorf("X-PM-SESSION-KEY lines = %+v, want one, AQID", ps)
	}
}

func TestInviteCancelKeepList(t *testing.T) {
	t.Parallel()
	in := newInvite(mail.KindCancel, meeting(t))
	in.Events[0].SessionKey = []byte{1, 2, 3}
	in.Comment = "Sorry,\r\nno room"
	m := build(t, in)
	if m.Method != "CANCEL" {
		t.Errorf("Method = %q, want CANCEL", m.Method)
	}
	cal, evs := decoded(t, m.ICS)
	if p, _ := cal.Get("METHOD"); p.Value != "CANCEL" {
		t.Errorf("METHOD = %q, want CANCEL", p.Value)
	}
	ev := evs[0]
	want := sorted("UID", "DTSTART", "DTEND", "SEQUENCE", "ORGANIZER", "RRULE", "LOCATION", "SUMMARY",
		"COMMENT", "DTSTAMP", "X-PM-SHARED-EVENT-ID", "ATTENDEE")
	if got := names(ev); !slices.Equal(got, want) {
		t.Errorf("VEVENT properties = %v, want %v", got, want)
	}
	if p, _ := ev.Get("ATTENDEE"); p.Line() != "ATTENDEE:mailto:bob@example.org" {
		t.Errorf("ATTENDEE = %q, want the bare address", p.Line())
	}
	if p, _ := ev.Get("COMMENT"); p.Value != `Sorry\,\nno room` {
		t.Errorf("COMMENT = %q, want the given comment escaped, not the client's", p.Value)
	}
	if p, _ := ev.Get("X-PM-SHARED-EVENT-ID"); p.Value != "shared-1" {
		t.Errorf("X-PM-SHARED-EVENT-ID = %q, want shared-1", p.Value)
	}
	if !strings.Contains(m.Body, "Sorry,\nno room") {
		t.Errorf("Body %q lacks the comment", m.Body)
	}

	in.Comment = ""
	_, evs = decoded(t, build(t, in).ICS)
	if p, ok := evs[0].Get("COMMENT"); ok {
		t.Errorf("no comment given, the CANCEL carries %q", p.Line())
	}
}

func exception(t *testing.T, rid, start, tz string) ical.Component {
	t.Helper()
	return vevent(t, "UID:k1@pcb.test", "RECURRENCE-ID;TZID=Europe/Paris:"+rid, "DTSTART;TZID="+tz+":"+start,
		"SEQUENCE:2", "SUMMARY:Kick-off", "ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
}

func TestInviteSeriesCarriesExceptions(t *testing.T) {
	t.Parallel()
	ex1 := exception(t, "20261216T090000", "20261216T100000", "Europe/Paris")
	ex2 := exception(t, "20261223T090000", "20261223T110000", "Europe/Paris")
	_, evs := decoded(t, build(t, newInvite(mail.KindUpdate, ex1, meeting(t), ex2)).ICS)
	if len(evs) != 3 {
		t.Fatalf("%d VEVENTs, want 3", len(evs))
	}
	if _, ok := evs[0].Get("RECURRENCE-ID"); ok {
		t.Error("the first VEVENT is an exception, want the master first")
	}
	for i, wantRID := range map[int]string{1: "20261216T090000", 2: "20261223T090000"} {
		if p, _ := evs[i].Get("RECURRENCE-ID"); p.Value != wantRID {
			t.Errorf("VEVENT %d RECURRENCE-ID = %q, want %q", i, p.Value, wantRID)
		}
	}
	for i, ev := range evs {
		if p, _ := ev.Get("UID"); p.Value != "k1@pcb.test" {
			t.Errorf("VEVENT %d UID = %q", i, p.Value)
		}
		if p, _ := ev.Get("DTSTAMP"); p.Value != "20261209T143005Z" {
			t.Errorf("VEVENT %d DTSTAMP = %q, want Now", i, p.Value)
		}
		if p, _ := ev.Get("X-PM-SHARED-EVENT-ID"); p.Value != "shared-1" {
			t.Errorf("VEVENT %d X-PM-SHARED-EVENT-ID = %q", i, p.Value)
		}
	}

	other := vevent(t, "UID:other@pcb.test", "RECURRENCE-ID;TZID=Europe/Paris:20261216T090000",
		"DTSTART;TZID=Europe/Paris:20261216T100000", "ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	if _, err := mail.BuildInvite(newInvite(mail.KindUpdate, meeting(t), other)); err == nil {
		t.Error("two UIDs: nil error")
	}
	if _, err := mail.BuildInvite(newInvite(mail.KindUpdate, meeting(t), meeting(t))); err == nil {
		t.Error("two masters: nil error")
	}
}

// Proton gives each exception row its own shared event ID and session key:
// each VEVENT carries its row's, never another's; a CANCEL never a key.
func TestInviteSeriesCarriesEachRowsSharedID(t *testing.T) {
	t.Parallel()
	in := newInvite(mail.KindUpdate)
	in.Events = []mail.InviteEvent{
		{Event: exception(t, "20261216T090000", "20261216T100000", "Europe/Paris"), SharedEventID: "shared-ex1", SessionKey: []byte{2}},
		{Event: meeting(t), SharedEventID: "shared-master", SessionKey: []byte{1}},
		{Event: exception(t, "20261223T090000", "20261223T110000", "Europe/Paris"), SharedEventID: "shared-ex2"},
	}
	want := []struct{ id, key string }{{"shared-master", "AQ=="}, {"shared-ex1", "Ag=="}, {"shared-ex2", ""}}
	_, evs := decoded(t, build(t, in).ICS)
	if len(evs) != 3 {
		t.Fatalf("%d VEVENTs, want 3", len(evs))
	}
	for i, ev := range evs {
		if ids := all(ev, "X-PM-SHARED-EVENT-ID"); len(ids) != 1 || ids[0].Value != want[i].id {
			t.Errorf("VEVENT %d X-PM-SHARED-EVENT-ID lines = %+v, want one, %s", i, ids, want[i].id)
		}
		keys := all(ev, "X-PM-SESSION-KEY")
		switch {
		case want[i].key == "" && len(keys) != 0:
			t.Errorf("VEVENT %d carries X-PM-SESSION-KEY %+v, want none (its row has no key)", i, keys)
		case want[i].key != "" && (len(keys) != 1 || keys[0].Value != want[i].key):
			t.Errorf("VEVENT %d X-PM-SESSION-KEY lines = %+v, want one, %s", i, keys, want[i].key)
		}
	}

	in.Kind = mail.KindCancel
	_, evs = decoded(t, build(t, in).ICS)
	for i, ev := range evs {
		if p, _ := ev.Get("X-PM-SHARED-EVENT-ID"); p.Value != want[i].id {
			t.Errorf("CANCEL VEVENT %d X-PM-SHARED-EVENT-ID = %q, want %s", i, p.Value, want[i].id)
		}
		if p, ok := ev.Get("X-PM-SESSION-KEY"); ok {
			t.Errorf("CANCEL VEVENT %d carries %q", i, p.Line())
		}
	}
}

// offsetAt is the UTC offset vtz gives at, read back by its observances
// alone (its TZID renamed so that Zone cannot fall back to Go's zone).
func offsetAt(t *testing.T, vtz ical.Component, at time.Time) int {
	t.Helper()
	probe := vtz.Clone()
	for i, it := range probe.Items {
		if it.Comp == nil && it.Prop.Name == "TZID" {
			probe.Items[i].Prop.Value = "pcb test zone"
		}
	}
	cal := ical.Component{Name: "VCALENDAR", Items: []ical.Item{{Prop: ical.Property{Name: "VERSION", Value: "2.0"}}, {Comp: &probe}}}
	loc, err := ical.Zone(cal.Bytes())
	if err != nil {
		t.Fatalf("the VTIMEZONE does not read back: %v", err)
	}
	_, off := at.In(loc).Zone()
	return off
}

func tzids(cal ical.Component) map[string]ical.Component {
	out := map[string]ical.Component{}
	for _, tz := range cal.Subs("VTIMEZONE") {
		p, _ := tz.Get("TZID")
		out[p.Value] = tz
	}
	return out
}

func TestInviteVTimezonesPerZoneUsed(t *testing.T) {
	t.Parallel()
	ex := exception(t, "20261216T090000", "20261216T100000", "America/New_York")
	m := build(t, newInvite(mail.KindUpdate, meeting(t), ex))
	cal, _ := decoded(t, m.ICS)
	zones := tzids(cal)
	if len(zones) != 2 || len(cal.Subs("VTIMEZONE")) != 2 {
		t.Fatalf("VTIMEZONEs %v, want one per TZID: Europe/Paris and America/New_York", slices.Sorted(maps.Keys(zones)))
	}
	for name, at := range map[string]time.Time{
		"Europe/Paris":     time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC),
		"America/New_York": time.Date(2027, 7, 1, 9, 0, 0, 0, time.UTC),
	} {
		tz, ok := zones[name]
		if !ok {
			t.Errorf("no VTIMEZONE for %s", name)
			continue
		}
		loc, _ := time.LoadLocation(name)
		if _, want := at.In(loc).Zone(); offsetAt(t, tz, at) != want {
			t.Errorf("%s: VTIMEZONE offset at %s = %d, want %d", name, at, offsetAt(t, tz, at), want)
		}
	}
	// The VTIMEZONEs come before the VEVENTs.
	if i, j := strings.Index(string(m.ICS), "BEGIN:VTIMEZONE"), strings.Index(string(m.ICS), "BEGIN:VEVENT"); i < 0 || i > j {
		t.Error("a VTIMEZONE follows a VEVENT, want them first")
	}

	for name, ev := range map[string]ical.Component{
		"all-day": vevent(t, "UID:a@pcb.test", "DTSTART;VALUE=DATE:20261209", "DTEND;VALUE=DATE:20261210", "SUMMARY:A",
			"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org"),
		"floating": vevent(t, "UID:f@pcb.test", "DTSTART:20261209T090000", "SUMMARY:F",
			"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org"),
		"UTC": vevent(t, "UID:u@pcb.test", "DTSTART:20261209T090000Z", "SUMMARY:U",
			"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org"),
	} {
		if strings.Contains(string(build(t, newInvite(mail.KindInvitation, ev)).ICS), "VTIMEZONE") {
			t.Errorf("%s event: the ICS carries a VTIMEZONE, want none", name)
		}
	}
}

// A series started decades ago in a zone without a fixed rule: the
// VTIMEZONE covers the recent years only, which a full span could not
// (ical.VTimezone refuses Asia/Jerusalem from 1996 to 2027).
func TestInviteVTimezoneSpanBounded(t *testing.T) {
	t.Parallel()
	master := vevent(t, "UID:j@pcb.test", "DTSTART;TZID=Asia/Jerusalem:19961209T090000", "DTEND;TZID=Asia/Jerusalem:19961209T100000",
		"RRULE:FREQ=WEEKLY", "SUMMARY:Weekly", "ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	ex := vevent(t, "UID:j@pcb.test", "RECURRENCE-ID;TZID=Asia/Jerusalem:20261216T090000", "DTSTART;TZID=Asia/Jerusalem:20261216T100000",
		"SUMMARY:Weekly", "ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	m, err := mail.BuildInvite(newInvite(mail.KindUpdate, master, ex))
	if err != nil {
		t.Fatalf("BuildInvite: %v", err)
	}
	cal, _ := decoded(t, m.ICS)
	tz, ok := tzids(cal)["Asia/Jerusalem"]
	if !ok {
		t.Fatal("no VTIMEZONE for Asia/Jerusalem")
	}
	loc, _ := time.LoadLocation("Asia/Jerusalem")
	for _, at := range []time.Time{
		time.Date(2022, 7, 1, 9, 0, 0, 0, time.UTC), // five years before the latest
		time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC),
		time.Date(2027, 7, 1, 9, 0, 0, 0, time.UTC), // within a year after it
	} {
		if _, want := at.In(loc).Zone(); offsetAt(t, tz, at) != want {
			t.Errorf("offset at %s = %d, want %d", at, offsetAt(t, tz, at), want)
		}
	}
}

// A series started years ago in a zone that changed its rules since:
// the VTIMEZONE covers today's occurrences, not only the years of the
// dates written (Mexico City dropped summer time in late 2022).
func TestInviteVTimezoneCoversNow(t *testing.T) {
	t.Parallel()
	ev := vevent(t, "UID:m@pcb.test", "DTSTART;TZID=America/Mexico_City:20190107T090000",
		"DTEND;TZID=America/Mexico_City:20190107T100000", "RRULE:FREQ=WEEKLY", "SUMMARY:Weekly",
		"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	cal, _ := decoded(t, build(t, newInvite(mail.KindUpdate, ev)).ICS) // Now: 9 Dec 2026
	tz, ok := tzids(cal)["America/Mexico_City"]
	if !ok {
		t.Fatal("no VTIMEZONE for America/Mexico_City")
	}
	for _, at := range []time.Time{
		time.Date(2026, 7, 6, 15, 0, 0, 0, time.UTC), // a summer occurrence this year
		time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC),
		time.Date(2027, 7, 5, 15, 0, 0, 0, time.UTC),
	} {
		if got := offsetAt(t, tz, at); got != -6*3600 {
			t.Errorf("offset at %s = %d, want -21600 (no summer time since 2022)", at, got)
		}
	}

	// A single event keeps the span of its own dates: summer 2019 had
	// summer time.
	once := vevent(t, "UID:o@pcb.test", "DTSTART;TZID=America/Mexico_City:20190708T090000", "SUMMARY:Once",
		"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	cal, _ = decoded(t, build(t, newInvite(mail.KindUpdate, once)).ICS)
	at := time.Date(2019, 7, 8, 14, 0, 0, 0, time.UTC)
	if got := offsetAt(t, tzids(cal)["America/Mexico_City"], at); got != -5*3600 {
		t.Errorf("single event: offset at %s = %d, want -18000", at, got)
	}
}

func kickoff(t *testing.T, extra ...string) ical.Component {
	t.Helper()
	return vevent(t, append([]string{"UID:k3@pcb.test", "DTSTART;TZID=Europe/Paris:20261209T090000",
		"DTEND;TZID=Europe/Paris:20261209T100000", "SUMMARY:Kick-off", "ORGANIZER:mailto:olive@example.org",
		"ATTENDEE:mailto:bob@example.org"}, extra...)...)
}

func TestInviteSubjects(t *testing.T) {
	t.Parallel()
	for kind, want := range map[mail.InviteKind]string{
		mail.KindInvitation: "Invitation: Kick-off, Wed 9 Dec 2026 09:00 (Europe/Paris)",
		mail.KindUpdate:     "Updated: Kick-off, Wed 9 Dec 2026 09:00 (Europe/Paris)",
		mail.KindCancel:     "Cancelled: Kick-off, Wed 9 Dec 2026 09:00 (Europe/Paris)",
	} {
		if got := build(t, newInvite(kind, kickoff(t))).Subject; got != want {
			t.Errorf("kind %d: Subject = %q, want %q", kind, got, want)
		}
	}
	untitled := vevent(t, "UID:n@pcb.test", "DTSTART;VALUE=DATE:20261209", "ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	if got, want := build(t, newInvite(mail.KindInvitation, untitled)).Subject, "Invitation: (no title), Wed 9 Dec 2026"; got != want {
		t.Errorf("untitled: Subject = %q, want %q", got, want)
	}
}

func lines(body string) []string { return strings.Split(body, "\n") }

func hasLine(body, want string) bool { return slices.Contains(lines(body), want) }

func TestInviteBodies(t *testing.T) {
	t.Parallel()
	ev := kickoff(t, "LOCATION:Room 1", `DESCRIPTION:Agenda\, first draft\nthen lunch`)
	body := build(t, newInvite(mail.KindInvitation, ev)).Body
	for _, want := range []string{
		"Olive Organizer (olive@example.org) invites you to: Kick-off",
		"When: Wed 9 Dec 2026 09:00 (Europe/Paris)",
		"Where: Room 1",
		"Agenda, first draft",
		"then lunch",
	} {
		if !hasLine(body, want) {
			t.Errorf("invitation body lacks the line %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Changed") {
		t.Errorf("invitation body names changes:\n%s", body)
	}

	in := newInvite(mail.KindUpdate, ev)
	in.Changed = []mail.Field{mail.FieldLocation, mail.FieldTime}
	body = build(t, in).Body
	if !hasLine(body, "Olive Organizer (olive@example.org) has updated: Kick-off") {
		t.Errorf("update body lacks who updated what:\n%s", body)
	}
	if !hasLine(body, "Changed: time, place") {
		t.Errorf("update body lacks the line %q:\n%s", "Changed: time, place", body)
	}
	if strings.Contains(body, "title") || strings.Contains(body, "description") {
		t.Errorf("update body names an unchanged field:\n%s", body)
	}

	occ := exception(t, "20261216T090000", "20261216T100000", "Europe/Paris")
	m := build(t, newInvite(mail.KindCancel, occ))
	if !hasLine(m.Body, "Olive Organizer (olive@example.org) has cancelled one occurrence of: Kick-off") ||
		!hasLine(m.Body, "When: Wed 16 Dec 2026 10:00 (Europe/Paris)") {
		t.Errorf("occurrence cancel body does not name the occurrence:\n%s", m.Body)
	}
	if m.Subject != "Cancelled: Kick-off, Wed 16 Dec 2026 10:00 (Europe/Paris)" {
		t.Errorf("occurrence cancel Subject = %q", m.Subject)
	}
	_, evs := decoded(t, m.ICS)
	if p, _ := evs[0].Get("RECURRENCE-ID"); p.Line() != "RECURRENCE-ID;TZID=Europe/Paris:20261216T090000" {
		t.Errorf("RECURRENCE-ID = %q, want it as stored", p.Line())
	}

	upd := build(t, newInvite(mail.KindUpdate, occ))
	if !hasLine(upd.Body, "Olive Organizer (olive@example.org) has updated one occurrence of: Kick-off") ||
		!hasLine(upd.Body, "When: Wed 16 Dec 2026 10:00 (Europe/Paris)") {
		t.Errorf("occurrence update body does not say it is one occurrence:\n%s", upd.Body)
	}

	whole := build(t, newInvite(mail.KindCancel, meeting(t))).Body
	if !hasLine(whole, "Olive Organizer (olive@example.org) has cancelled: Kick-off") || !hasLine(whole, "Every occurrence is cancelled.") {
		t.Errorf("series cancel body:\n%s", whole)
	}

	allDay := vevent(t, "UID:a@pcb.test", "DTSTART;VALUE=DATE:20261209", "SUMMARY:Offsite",
		"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	in = newInvite(mail.KindInvitation, allDay)
	in.FromName = ""
	body = build(t, in).Body
	if !hasLine(body, "olive@example.org invites you to: Offsite") || !hasLine(body, "When: Wed 9 Dec 2026, all day") {
		t.Errorf("all-day body without a From name:\n%s", body)
	}
	if strings.Contains(body, "Where:") {
		t.Errorf("no LOCATION, the body names a place:\n%s", body)
	}
}

func TestInviteKeepsEscapingAndOneLineSubject(t *testing.T) {
	t.Parallel()
	const line = `SUMMARY:Lunch\, then\nreview — café`
	ev := vevent(t, "UID:e@pcb.test", "DTSTART:20261209T110000Z", line,
		"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
	m := build(t, newInvite(mail.KindInvitation, ev))
	if want := "Invitation: Lunch, then review — café, Wed 9 Dec 2026 11:00 (UTC)"; m.Subject != want {
		t.Errorf("Subject = %q, want %q", m.Subject, want)
	}
	if first := lines(m.Body)[0]; !strings.HasSuffix(first, "invites you to: Lunch, then review — café") {
		t.Errorf("Body's first line %q is cut or escaped", first)
	}
	_, evs := decoded(t, m.ICS)
	if p, _ := evs[0].Get("SUMMARY"); p.Line() != line {
		t.Errorf("SUMMARY = %q, want %q byte for byte", p.Line(), line)
	}
	if !strings.Contains(string(m.ICS), "\r\n") || strings.Contains(strings.ReplaceAll(string(m.ICS), "\r\n", ""), "\n") {
		t.Error("the ICS is not CRLF throughout")
	}
}

func TestInviteRefusals(t *testing.T) {
	t.Parallel()
	good := newInvite(mail.KindInvitation, meeting(t))
	if _, err := mail.BuildInvite(good); err != nil {
		t.Fatalf("the good invite: %v", err)
	}
	noOrganizer := vevent(t, "UID:k1@pcb.test", "DTSTART:20261209T080000Z", "SUMMARY:S", "ATTENDEE:mailto:bob@example.org")
	noAttendee := vevent(t, "UID:k1@pcb.test", "DTSTART:20261209T080000Z", "SUMMARY:S", "ORGANIZER:mailto:olive@example.org")
	bad := map[string]func(*mail.Invite){
		"no events": func(in *mail.Invite) { in.Events = nil },
		"no UID": func(in *mail.Invite) {
			in.Events = rows(vevent(t, "DTSTART:20261209T080000Z", "ORGANIZER:mailto:o@x", "ATTENDEE:mailto:b@x"))
		},
		"no ORGANIZER":            func(in *mail.Invite) { in.Events = rows(noOrganizer) },
		"no ORGANIZER, cancel":    func(in *mail.Invite) { in.Kind, in.Events = mail.KindCancel, rows(noOrganizer) },
		"cancel no ATTENDEE":      func(in *mail.Invite) { in.Kind, in.Events = mail.KindCancel, rows(noAttendee) },
		"zero Now":                func(in *mail.Invite) { in.Now = time.Time{} },
		"invitation no ATTENDEE":  func(in *mail.Invite) { in.Events = rows(noAttendee) },
		"update no ATTENDEE":      func(in *mail.Invite) { in.Kind, in.Events = mail.KindUpdate, rows(noAttendee) },
		"empty From":              func(in *mail.Invite) { in.From = "" },
		"From with CR LF":         func(in *mail.Invite) { in.From = "olive@example.org\r\nBcc: z@x" },
		"From with LF":            func(in *mail.Invite) { in.From = "olive@example.org\nBcc: z@x" },
		"FromName with CR LF":     func(in *mail.Invite) { in.FromName = "Olive\r\nBcc: z@x" },
		"kind 0":                  func(in *mail.Invite) { in.Kind = 0 },
		"unknown kind":            func(in *mail.Invite) { in.Kind = 9 },
		"no shared event ID":      func(in *mail.Invite) { in.Events[0].SharedEventID = "" },
		"shared event ID with LF": func(in *mail.Invite) { in.Events[0].SharedEventID = "s\nX-EVIL:1" },
		"an exception without ID": func(in *mail.Invite) {
			in.Kind, in.Events = mail.KindUpdate, rows(meeting(t), exception(t, "20261216T090000", "20261216T100000", "Europe/Paris"))
			in.Events[1].SharedEventID = ""
		},
		"comment on a REQUEST":     func(in *mail.Invite) { in.Comment = "hi" },
		"changes on an invitation": func(in *mail.Invite) { in.Changed = []mail.Field{mail.FieldTime} },
		"unknown field":            func(in *mail.Invite) { in.Kind, in.Changed = mail.KindUpdate, []mail.Field{"colour"} },
		"zone past the VTIMEZONEs": func(in *mail.Invite) { in.Events = rows(kickoffIn(t, "22501209T090000")) },
		"unknown TZID in an EXDATE": func(in *mail.Invite) {
			in.Events = rows(kickoff(t, "RRULE:FREQ=DAILY", "EXDATE;TZID=Mars/Base:20261210T090000"))
		},
	}
	for name, mut := range bad {
		in := good
		in.Events = slices.Clone(good.Events)
		mut(&in)
		if m, err := mail.BuildInvite(in); err == nil {
			t.Errorf("%s: nil error, ICS:\n%s", name, m.ICS)
		}
	}
}

func kickoffIn(t *testing.T, start string) ical.Component {
	t.Helper()
	return vevent(t, "UID:k1@pcb.test", "DTSTART;TZID=Europe/Paris:"+start, "SUMMARY:Far",
		"ORGANIZER:mailto:olive@example.org", "ATTENDEE:mailto:bob@example.org")
}

func TestAttendeeTokenUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ uid, email, want string }{
		// printf %s 'uid-1bob@example.org' | sha1sum
		{"uid-1", "Bob@Example.org", "caee17e1fb792dddd5cddd28cd801ac2b4f2d49b"},
		// printf %s 'u1@pcb.testguest@alias.example.org' | sha1sum (aliasplan's former test)
		{"u1@pcb.test", "Guest@Alias.example.org", "1328adabd15698075ad3f1f9427cc03c2ec9b773"},
	} {
		if got := mail.AttendeeToken(tc.uid, tc.email); got != tc.want {
			t.Errorf("AttendeeToken(%q, %q) = %s, want %s", tc.uid, tc.email, got, tc.want)
		}
	}
}
