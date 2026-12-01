package ical

import (
	"strings"
	"testing"
	"time"
)

// qCal is a VCALENDAR of the given VEVENTs (xEvent's).
func qCal(events ...string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//pcb//proton-calendar-bridge//EN\r\n" + strings.Join(events, "") + "END:VCALENDAR\r\n")
}

// qRange is [from, to) of two RFC 3339 instants, "" for an open end.
func qRange(t *testing.T, from, to string) *TimeRange {
	t.Helper()
	r := &TimeRange{}
	if from != "" {
		r.Start = xInstant(t, from)
	}
	if to != "" {
		r.End = xInstant(t, to)
	}
	return r
}

// qEvents is the filter VCALENDAR > VEVENT with ev as the VEVENT's.
func qEvents(ev CompFilter) CompFilter {
	ev.Name = "VEVENT"
	return CompFilter{Name: "VCALENDAR", Comps: []CompFilter{ev}}
}

// The one-hour event of 2027-01-15 at 08:00 UTC.
var qHour = xEvent("DTSTART:20270115T080000Z", "DTEND:20270115T090000Z", "SUMMARY:Standup")

func TestMatchTimeRangeFollowsTheVEVENTTableOfRFC4791(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, event, from, to string
		want                  bool
	}{
		{"inside", qHour, "2027-01-15T08:30:00Z", "2027-01-15T08:45:00Z", true},
		{"range ends at the start", qHour, "2027-01-15T07:00:00Z", "2027-01-15T08:00:00Z", false},
		{"range starts at the end", qHour, "2027-01-15T09:00:00Z", "2027-01-15T10:00:00Z", false},
		{"open start", qHour, "", "2027-01-15T08:00:01Z", true},
		{"open end", qHour, "2027-01-15T08:59:59Z", "", true},
		{"open end after it", qHour, "2027-01-15T09:00:00Z", "", false},
		{"duration", xEvent("DTSTART:20270115T080000Z", "DURATION:PT2H"), "2027-01-15T09:30:00Z", "2027-01-15T10:30:00Z", true},
		// No DTEND or DURATION on a DATE-TIME start: zero length, it meets a
		// range that holds its start.
		{"instant at the range start", xEvent("DTSTART:20270115T080000Z"), "2027-01-15T08:00:00Z", "2027-01-15T09:00:00Z", true},
		{"instant at the range end", xEvent("DTSTART:20270115T080000Z"), "2027-01-15T07:00:00Z", "2027-01-15T08:00:00Z", false},
		// A DATE start without DTEND lasts its day.
		{"all-day", xEvent("DTSTART;VALUE=DATE:20270115"), "2027-01-15T23:00:00Z", "2027-01-16T01:00:00Z", true},
		{"all-day the day after", xEvent("DTSTART;VALUE=DATE:20270115"), "2027-01-16T00:00:00Z", "2027-01-16T01:00:00Z", false},
		{"TZID", xEvent("DTSTART;TZID=Europe/Paris:20270115T090000", "DTEND;TZID=Europe/Paris:20270115T100000"),
			"2027-01-15T08:00:00Z", "2027-01-15T08:30:00Z", true},
		{"TZID read as UTC would miss", xEvent("DTSTART;TZID=Europe/Paris:20270115T090000", "DTEND;TZID=Europe/Paris:20270115T100000"),
			"2027-01-15T09:00:00Z", "2027-01-15T10:00:00Z", false},
	} {
		got := Match(qCal(tc.event), qEvents(CompFilter{Range: qRange(t, tc.from, tc.to)}), time.UTC)
		if got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMatchTimeRangeReadsAllDayAndFloatingTimesInTheZone(t *testing.T) {
	t.Parallel()
	paris := xLoc(t, "Europe/Paris")
	allDay := qCal(xEvent("DTSTART;VALUE=DATE:20270115", "DTEND;VALUE=DATE:20270116"))
	floating := qCal(xEvent("DTSTART:20270115T090000", "DTEND:20270115T100000"))
	// 2027-01-15 in Paris ends at 23:00 UTC.
	late := qEvents(CompFilter{Range: qRange(t, "2027-01-15T23:30:00Z", "2027-01-16T00:30:00Z")})
	if !Match(allDay, late, time.UTC) || Match(allDay, late, paris) {
		t.Errorf("all-day: the day must be read in the zone (UTC %v, Paris %v)", Match(allDay, late, time.UTC), Match(allDay, late, paris))
	}
	// 09:00 floating is 08:00 UTC in Paris.
	eight := qEvents(CompFilter{Range: qRange(t, "2027-01-15T08:00:00Z", "2027-01-15T08:30:00Z")})
	if Match(floating, eight, time.UTC) || !Match(floating, eight, paris) {
		t.Errorf("floating: the time must be read in the zone (UTC %v, Paris %v)", Match(floating, eight, time.UTC), Match(floating, eight, paris))
	}
}

func TestMatchTimeRangeExpandsTheRecurrenceSet(t *testing.T) {
	t.Parallel()
	weekly := xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=WEEKLY;COUNT=10")
	for _, tc := range []struct {
		name     string
		events   []string
		from, to string
		want     bool
	}{
		{"third occurrence", []string{weekly}, "2027-01-18T08:30:00Z", "2027-01-18T08:40:00Z", true},
		{"between occurrences", []string{weekly}, "2027-01-19T00:00:00Z", "2027-01-25T00:00:00Z", false},
		{"after the COUNT", []string{weekly}, "2027-03-15T00:00:00Z", "2027-03-16T00:00:00Z", false},
		{"an EXDATE removes it", []string{xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=WEEKLY;COUNT=10",
			"EXDATE:20270118T080000Z")}, "2027-01-18T00:00:00Z", "2027-01-19T00:00:00Z", false},
		{"an override moves it away", []string{weekly, xEvent("RECURRENCE-ID:20270118T080000Z", "DTSTART:20270119T080000Z",
			"DTEND:20270119T090000Z")}, "2027-01-18T00:00:00Z", "2027-01-19T00:00:00Z", false},
		{"to where it now is", []string{weekly, xEvent("RECURRENCE-ID:20270118T080000Z", "DTSTART:20270119T080000Z",
			"DTEND:20270119T090000Z")}, "2027-01-19T00:00:00Z", "2027-01-20T00:00:00Z", true},
	} {
		if got := Match(qCal(tc.events...), qEvents(CompFilter{Range: qRange(t, tc.from, tc.to)}), time.UTC); got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The other tests of a comp-filter apply to the VEVENT whose instance is in
// the range: an override's own properties, not its master's.
func TestMatchTestsTheComponentWhoseInstanceIsInTheRange(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=WEEKLY;COUNT=10", "SUMMARY:Weekly"),
		xEvent("RECURRENCE-ID:20270118T080000Z", "DTSTART:20270118T080000Z", "DTEND:20270118T090000Z", "SUMMARY:Special"))
	summary := func(text, from, to string) CompFilter {
		return qEvents(CompFilter{Range: qRange(t, from, to), Props: []PropFilter{{Name: "SUMMARY", Text: &TextMatch{Text: text}}}})
	}
	if !Match(cal, summary("special", "2027-01-18T00:00:00Z", "2027-01-19T00:00:00Z"), time.UTC) {
		t.Error("the override's SUMMARY in its own week does not match")
	}
	if Match(cal, summary("special", "2027-01-11T00:00:00Z", "2027-01-12T00:00:00Z"), time.UTC) {
		t.Error("the master's instance matched the override's SUMMARY")
	}
	if Match(cal, summary("weekly", "2027-01-18T00:00:00Z", "2027-01-19T00:00:00Z"), time.UTC) {
		t.Error("the master's SUMMARY matched in a week only its override is in")
	}
}

func TestMatchCompFilterPresence(t *testing.T) {
	t.Parallel()
	cal := qCal(qHour)
	for _, tc := range []struct {
		name string
		f    CompFilter
		want bool
	}{
		{"VCALENDAR alone", CompFilter{Name: "VCALENDAR"}, true},
		{"VCALENDAR is not defined", CompFilter{Name: "VCALENDAR", NotDefined: true}, false},
		{"another top component", CompFilter{Name: "VTODO"}, false},
		{"VEVENT", qEvents(CompFilter{}), true},
		{"vevent, any case", CompFilter{Name: "VCALENDAR", Comps: []CompFilter{{Name: "vevent"}}}, true},
		{"VEVENT is not defined", qEvents(CompFilter{NotDefined: true}), false},
		{"VTODO", CompFilter{Name: "VCALENDAR", Comps: []CompFilter{{Name: "VTODO"}}}, false},
		{"VTODO is not defined", CompFilter{Name: "VCALENDAR", Comps: []CompFilter{{Name: "VTODO", NotDefined: true}}}, true},
		{"VALARM", qEvents(CompFilter{Comps: []CompFilter{{Name: "VALARM"}}}), false},
		{"every child must match", CompFilter{Name: "VCALENDAR", Comps: []CompFilter{{Name: "VEVENT"}, {Name: "VTODO"}}}, false},
	} {
		if got := Match(cal, tc.f, time.UTC); got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMatchPropFilters(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("DTSTART:20270115T080000Z", "DTEND:20270115T090000Z", `SUMMARY:Daily standup\, team É`,
		"STATUS:CONFIRMED", "ATTENDEE;CN=Ann;PARTSTAT=ACCEPTED:mailto:ann@example.org",
		"ATTENDEE;CN=\"Bob\";PARTSTAT=DECLINED:mailto:bob@example.org"))
	prop := func(pf PropFilter) CompFilter { return qEvents(CompFilter{Props: []PropFilter{pf}}) }
	for _, tc := range []struct {
		name string
		f    CompFilter
		want bool
	}{
		{"defined", prop(PropFilter{Name: "SUMMARY"}), true},
		{"not defined", prop(PropFilter{Name: "LOCATION", NotDefined: true}), true},
		{"defined, said not to be", prop(PropFilter{Name: "SUMMARY", NotDefined: true}), false},
		{"absent", prop(PropFilter{Name: "LOCATION"}), false},
		{"casemap substring", prop(PropFilter{Name: "SUMMARY", Text: &TextMatch{Text: "STANDUP"}}), true},
		{"the value is unescaped", prop(PropFilter{Name: "SUMMARY", Text: &TextMatch{Text: "standup, team"}}), true},
		{"octet is exact", prop(PropFilter{Name: "SUMMARY", Text: &TextMatch{Text: "STANDUP", Octet: true}}), false},
		{"octet substring", prop(PropFilter{Name: "SUMMARY", Text: &TextMatch{Text: "standup", Octet: true}}), true},
		// i;ascii-casemap folds ASCII letters only (RFC 4790 §9.2).
		{"casemap keeps non-ASCII", prop(PropFilter{Name: "SUMMARY", Text: &TextMatch{Text: "é"}}), false},
		{"negated", prop(PropFilter{Name: "STATUS", Text: &TextMatch{Text: "CANCELLED", Negate: true}}), true},
		{"negated, matching", prop(PropFilter{Name: "STATUS", Text: &TextMatch{Text: "confirmed", Negate: true}}), false},
		{"negated on an absent property", prop(PropFilter{Name: "LOCATION", Text: &TextMatch{Text: "x", Negate: true}}), false},
		{"param text", prop(PropFilter{Name: "ATTENDEE", Params: []ParamFilter{{Name: "PARTSTAT", Text: &TextMatch{Text: "declined"}}}}), true},
		{"param of the same property", prop(PropFilter{Name: "ATTENDEE", Text: &TextMatch{Text: "ann@"},
			Params: []ParamFilter{{Name: "PARTSTAT", Text: &TextMatch{Text: "DECLINED"}}}}), false},
		{"quoted param", prop(PropFilter{Name: "ATTENDEE", Params: []ParamFilter{{Name: "CN", Text: &TextMatch{Text: "bob", Octet: false}}}}), true},
		{"param defined", prop(PropFilter{Name: "ATTENDEE", Params: []ParamFilter{{Name: "CN"}}}), true},
		{"param not defined", prop(PropFilter{Name: "ATTENDEE", Params: []ParamFilter{{Name: "ROLE", NotDefined: true}}}), true},
		{"param said not defined", prop(PropFilter{Name: "ATTENDEE", Params: []ParamFilter{{Name: "CN", NotDefined: true}}}), false},
		{"DTSTART in range", prop(PropFilter{Name: "DTSTART", Range: qRange(t, "2027-01-15T08:00:00Z", "2027-01-15T08:00:01Z")}), true},
		{"DTSTART at the range end", prop(PropFilter{Name: "DTSTART", Range: qRange(t, "2027-01-15T07:00:00Z", "2027-01-15T08:00:00Z")}), false},
	} {
		if got := Match(cal, tc.f, time.UTC); got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMatchPropTimeRangeOfADateCoversTheDay(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("DTSTART;VALUE=DATE:20270115"))
	f := func(from, to string) CompFilter {
		return qEvents(CompFilter{Props: []PropFilter{{Name: "DTSTART", Range: qRange(t, from, to)}}})
	}
	if !Match(cal, f("2027-01-15T22:00:00Z", "2027-01-15T23:00:00Z"), time.UTC) {
		t.Error("a range inside the date does not match")
	}
	if Match(cal, f("2027-01-16T00:00:00Z", "2027-01-16T01:00:00Z"), time.UTC) {
		t.Error("the day after matched")
	}
}

func TestMatchAlarmTimeRangeIsTheTriggerOfEachInstance(t *testing.T) {
	t.Parallel()
	alarm := "BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT15M\r\nEND:VALARM"
	cal := qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=DAILY;COUNT=5", alarm))
	f := func(from, to string) CompFilter {
		return qEvents(CompFilter{Comps: []CompFilter{{Name: "VALARM", Range: qRange(t, from, to)}}})
	}
	for _, tc := range []struct {
		name, from, to string
		want           bool
	}{
		{"the third day's trigger", "2027-01-06T07:40:00Z", "2027-01-06T07:50:00Z", true},
		{"the trigger is a point", "2027-01-06T07:45:01Z", "2027-01-06T08:30:00Z", false},
		{"after the last instance", "2027-01-09T07:40:00Z", "2027-01-09T07:50:00Z", false},
	} {
		if got := Match(cal, f(tc.from, tc.to), time.UTC); got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
	related := qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z",
		"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER;RELATED=END:PT5M\r\nREPEAT:2\r\nDURATION:PT10M\r\nEND:VALARM"))
	// End + 5 min, then twice more 10 min apart: 09:05, 09:15, 09:25.
	if !Match(related, f("2027-01-04T09:25:00Z", "2027-01-04T09:26:00Z"), time.UTC) {
		t.Error("the last repetition of an end-related alarm does not match")
	}
	if Match(related, f("2027-01-04T09:26:00Z", "2027-01-04T10:00:00Z"), time.UTC) {
		t.Error("a range after the last repetition matched")
	}
	absolute := qCal(xEvent("DTSTART:20270104T080000Z",
		"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER;VALUE=DATE-TIME:20270101T120000Z\r\nEND:VALARM"))
	if !Match(absolute, f("2027-01-01T12:00:00Z", "2027-01-01T12:01:00Z"), time.UTC) {
		t.Error("an absolute trigger does not match")
	}
}

// What pcb cannot read is kept: a client filters again, but never sees what
// a query lost.
func TestMatchKeepsWhatItCannotRead(t *testing.T) {
	t.Parallel()
	r := qEvents(CompFilter{Range: qRange(t, "2030-01-01T00:00:00Z", "2030-01-02T00:00:00Z")})
	for name, data := range map[string][]byte{
		"RDATE":         qCal(xEvent("DTSTART:20270104T080000Z", "RDATE:20270105T080000Z")),
		"unknown TZID":  qCal(xEvent("DTSTART;TZID=Mars/Olympus:20270104T080000")),
		"not iCalendar": []byte("not a calendar"),
	} {
		if !Match(data, r, time.UTC) {
			t.Errorf("%s: an object pcb cannot read was filtered out", name)
		}
	}
	if Match(qCal(qHour), r, time.UTC) {
		t.Error("the check is vacuous: a readable event out of the range matched")
	}
}

// Europe/Paris goes to summer time on 2027-03-28: 09:00 is 08:00 UTC
// before, 07:00 UTC after.
func TestMatchTimeRangeFollowsTheZoneAcrossDST(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("DTSTART;TZID=Europe/Paris:20270322T090000", "DTEND;TZID=Europe/Paris:20270322T093000", "RRULE:FREQ=WEEKLY"))
	f := func(from, to string) CompFilter { return qEvents(CompFilter{Range: qRange(t, from, to)}) }
	if !Match(cal, f("2027-03-29T07:00:00Z", "2027-03-29T07:15:00Z"), time.UTC) {
		t.Error("the occurrence after the change is not at 07:00 UTC")
	}
	if Match(cal, f("2027-03-29T08:00:00Z", "2027-03-29T08:15:00Z"), time.UTC) {
		t.Error("the occurrence after the change kept the winter offset")
	}
}

func TestMatchOpenRangesOnAnEndlessRule(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=DAILY"))
	if !Match(cal, qEvents(CompFilter{Range: qRange(t, "2040-01-01T00:00:00Z", "")}), time.UTC) {
		t.Error("an endless rule does not reach a range open towards the future")
	}
	if Match(cal, qEvents(CompFilter{Range: qRange(t, "", "2020-01-01T00:00:00Z")}), time.UTC) {
		t.Error("a range that ends before DTSTART matched")
	}
}

// A series whose master is gone is its overrides alone.
func TestMatchSeriesWithoutItsMaster(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("RECURRENCE-ID:20270105T080000Z", "DTSTART:20270120T080000Z", "DTEND:20270120T090000Z"))
	f := func(from, to string) CompFilter { return qEvents(CompFilter{Range: qRange(t, from, to)}) }
	if !Match(cal, f("2027-01-20T00:00:00Z", "2027-01-21T00:00:00Z"), time.UTC) {
		t.Error("the override at its own time does not match")
	}
	if Match(cal, f("2027-01-05T00:00:00Z", "2027-01-06T00:00:00Z"), time.UTC) {
		t.Error("the override matched at the time it was moved from")
	}
}

// An override carries its own alarms; the occurrence it replaces no longer
// rings.
func TestMatchAlarmOfAMovedOverride(t *testing.T) {
	t.Parallel()
	alarm := "BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT15M\r\nEND:VALARM"
	cal := qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=DAILY;COUNT=5", alarm),
		xEvent("RECURRENCE-ID:20270106T080000Z", "DTSTART:20270106T120000Z", "DTEND:20270106T130000Z", alarm))
	f := func(from, to string) CompFilter {
		return qEvents(CompFilter{Comps: []CompFilter{{Name: "VALARM", Range: qRange(t, from, to)}}})
	}
	if !Match(cal, f("2027-01-06T11:45:00Z", "2027-01-06T11:46:00Z"), time.UTC) {
		t.Error("the moved override's alarm does not match")
	}
	if Match(cal, f("2027-01-06T07:45:00Z", "2027-01-06T07:46:00Z"), time.UTC) {
		t.Error("the replaced occurrence's alarm matched")
	}
}

// A day of a trigger is nominal (RFC 5545 §3.3.6): the day before an
// occurrence just after the DST change is at the same wall clock.
func TestMatchAlarmDaysAreNominal(t *testing.T) {
	t.Parallel()
	cal := qCal(xEvent("DTSTART;TZID=Europe/Paris:20270326T090000", "DTEND;TZID=Europe/Paris:20270326T100000", "RRULE:FREQ=DAILY;COUNT=5",
		"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-P1D\r\nEND:VALARM"))
	f := func(from, to string) CompFilter {
		return qEvents(CompFilter{Comps: []CompFilter{{Name: "VALARM", Range: qRange(t, from, to)}}})
	}
	// The 2027-03-28 occurrence (07:00 UTC) rings on 03-27 at 09:00 Paris,
	// 08:00 UTC; 24 exact hours would be 07:00 UTC, which no trigger is.
	if !Match(cal, f("2027-03-27T08:00:00Z", "2027-03-27T08:01:00Z"), time.UTC) {
		t.Error("the trigger one nominal day before is not at 08:00 UTC")
	}
	if Match(cal, f("2027-03-27T07:00:00Z", "2027-03-27T07:01:00Z"), time.UTC) {
		t.Error("a trigger was placed 24 exact hours before")
	}
}

// An offset too large to place (hostile or broken data) cannot be decided:
// the alarm matches.
func TestMatchAlarmOffsetTooLargeToPlaceMatches(t *testing.T) {
	t.Parallel()
	for _, alarm := range []string{
		"TRIGGER:-P400000D",
		"TRIGGER:-PT15M\r\nREPEAT:9999\r\nDURATION:P99999W",
	} {
		cal := qCal(xEvent("DTSTART:20270104T080000Z", "BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\n"+alarm+"\r\nEND:VALARM"))
		f := qEvents(CompFilter{Comps: []CompFilter{{Name: "VALARM", Range: qRange(t, "0926-01-01T00:00:00Z", "0928-01-01T00:00:00Z")}}})
		if !Match(cal, f, time.UTC) {
			t.Errorf("%q: an alarm pcb cannot place was filtered out", alarm)
		}
	}
}

// RFC 4791 §9.9: a time range on DTSTART or DTEND tests every instance's
// value, DTEND inferred from DURATION.
func TestMatchPropTimeRangeTestsEveryInstance(t *testing.T) {
	t.Parallel()
	prop := func(name, from, to string) CompFilter {
		return qEvents(CompFilter{Props: []PropFilter{{Name: name, Range: qRange(t, from, to)}}})
	}
	weekly := qCal(xEvent("DTSTART:20270104T080000Z", "DURATION:PT1H", "RRULE:FREQ=WEEKLY;COUNT=4"))
	for _, tc := range []struct {
		name, prop, from, to string
		want                 bool
	}{
		{"third DTSTART", "DTSTART", "2027-01-18T08:00:00Z", "2027-01-18T08:00:01Z", true},
		{"between DTSTARTs", "DTSTART", "2027-01-18T08:00:01Z", "2027-01-25T08:00:00Z", false},
		{"after the COUNT", "DTSTART", "2027-02-01T08:00:00Z", "2027-02-02T00:00:00Z", false},
		{"third effective DTEND", "DTEND", "2027-01-18T09:00:00Z", "2027-01-18T09:00:01Z", true},
		{"no DTEND at the start", "DTEND", "2027-01-18T08:00:00Z", "2027-01-18T08:30:00Z", false},
	} {
		if got := Match(weekly, prop(tc.prop, tc.from, tc.to), time.UTC); got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
	allDay := qCal(xEvent("DTSTART;VALUE=DATE:20270104", "DTEND;VALUE=DATE:20270105", "RRULE:FREQ=DAILY;COUNT=3"))
	if !Match(allDay, prop("DTSTART", "2027-01-06T12:00:00Z", "2027-01-06T13:00:00Z"), time.UTC) {
		t.Error("the third day of an all-day series does not match its DTSTART")
	}
	if Match(allDay, prop("DTSTART", "2027-01-07T12:00:00Z", "2027-01-07T13:00:00Z"), time.UTC) {
		t.Error("an all-day DTSTART matched after its last day")
	}
	if Match(qCal(xEvent("DTSTART:20270104T080000Z")), prop("DTEND", "2027-01-01T00:00:00Z", ""), time.UTC) {
		t.Error("an event without DTEND or DURATION matched a DTEND range")
	}
}
