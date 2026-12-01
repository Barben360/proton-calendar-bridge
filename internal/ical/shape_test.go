package ical

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// sLines is the unfolded content lines of the shaped object, CRLF dropped.
func sLines(t *testing.T, data []byte) []string {
	t.Helper()
	top, err := Parse(data)
	if err != nil || len(top) != 1 {
		t.Fatalf("shaped object does not parse: %v", err)
	}
	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(top[0].Bytes()), "\r\n ", ""), "\r\n"), "\r\n")
}

func sShape(t *testing.T, data []byte, d DataRequest, loc *time.Location) []string {
	t.Helper()
	out, err := Shape(data, d, loc, 100)
	if err != nil {
		t.Fatalf("Shape: %v", err)
	}
	return sLines(t, out)
}

func sWant(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("shaped object:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestShapeWithoutARequestKeepsTheObject(t *testing.T) {
	t.Parallel()
	data := qCal(qHour)
	out, err := Shape(data, DataRequest{}, time.UTC, 100)
	if err != nil || string(out) != string(data) {
		t.Errorf("Shape = %q, %v; want the object unchanged", out, err)
	}
}

// RFC 4791 §9.6.5: one component per instance in the range, with its
// RECURRENCE-ID, no recurrence property, times in UTC, overrides as
// written, no VTIMEZONE.
func TestShapeExpandWritesOneComponentPerInstance(t *testing.T) {
	t.Parallel()
	data := qCal(
		"BEGIN:VTIMEZONE\r\nTZID:Europe/Paris\r\nEND:VTIMEZONE\r\n",
		xEvent("DTSTART;TZID=Europe/Paris:20270104T090000", "DTEND;TZID=Europe/Paris:20270104T100000",
			"RRULE:FREQ=WEEKLY;COUNT=10", "EXDATE;TZID=Europe/Paris:20270111T090000", "SUMMARY:Weekly",
			"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT15M\r\nEND:VALARM"),
		xEvent("RECURRENCE-ID;TZID=Europe/Paris:20270118T090000", "DTSTART;TZID=Europe/Paris:20270118T140000",
			"DTEND;TZID=Europe/Paris:20270118T150000", "SUMMARY:Moved"))
	got := sShape(t, data, DataRequest{Expand: qRange(t, "2027-01-04T00:00:00Z", "2027-01-26T00:00:00Z")}, time.UTC)
	sWant(t, got,
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//pcb//proton-calendar-bridge//EN",
		"BEGIN:VEVENT", "UID:u-x", "DTSTAMP:20261101T080000Z", "DTSTART:20270104T080000Z", "DTEND:20270104T090000Z",
		"RECURRENCE-ID:20270104T080000Z", "SUMMARY:Weekly",
		"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:x", "TRIGGER:-PT15M", "END:VALARM", "END:VEVENT",
		"BEGIN:VEVENT", "UID:u-x", "DTSTAMP:20261101T080000Z", "RECURRENCE-ID:20270118T080000Z", "DTSTART:20270118T130000Z",
		"DTEND:20270118T140000Z", "SUMMARY:Moved", "END:VEVENT",
		"BEGIN:VEVENT", "UID:u-x", "DTSTAMP:20261101T080000Z", "DTSTART:20270125T080000Z", "DTEND:20270125T090000Z",
		"RECURRENCE-ID:20270125T080000Z", "SUMMARY:Weekly",
		"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:x", "TRIGGER:-PT15M", "END:VALARM", "END:VEVENT",
		"END:VCALENDAR")
}

func TestShapeExpandKeepsDatesAndFloatingTimesAndDuration(t *testing.T) {
	t.Parallel()
	allDay := qCal(xEvent("DTSTART;VALUE=DATE:20270104", "DTEND;VALUE=DATE:20270105", "RRULE:FREQ=DAILY;COUNT=3"))
	got := sShape(t, allDay, DataRequest{Expand: qRange(t, "2027-01-05T00:00:00Z", "2027-01-06T00:00:00Z")}, time.UTC)
	sWant(t, got, "BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//pcb//proton-calendar-bridge//EN",
		"BEGIN:VEVENT", "UID:u-x", "DTSTAMP:20261101T080000Z", "DTSTART;VALUE=DATE:20270105", "DTEND;VALUE=DATE:20270106",
		"RECURRENCE-ID;VALUE=DATE:20270105", "END:VEVENT", "END:VCALENDAR")
	floating := qCal(xEvent("DTSTART:20270104T090000", "DURATION:PT1H"))
	got = sShape(t, floating, DataRequest{Expand: qRange(t, "2027-01-04T00:00:00Z", "2027-01-05T00:00:00Z")}, xLoc(t, "Europe/Paris"))
	sWant(t, got, "BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//pcb//proton-calendar-bridge//EN",
		"BEGIN:VEVENT", "UID:u-x", "DTSTAMP:20261101T080000Z", "DTSTART:20270104T090000", "DURATION:PT1H",
		"END:VEVENT", "END:VCALENDAR")
}

func TestShapeExpandOutOfRangeLeavesNoEvent(t *testing.T) {
	t.Parallel()
	got := sShape(t, qCal(qHour), DataRequest{Expand: qRange(t, "2028-01-01T00:00:00Z", "2028-01-02T00:00:00Z")}, time.UTC)
	sWant(t, got, "BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//pcb//proton-calendar-bridge//EN", "END:VCALENDAR")
}

func TestShapeExpandPastTheCapIsErrTooManyInstances(t *testing.T) {
	t.Parallel()
	daily := qCal(xEvent("DTSTART:20270101T080000Z", "DTEND:20270101T090000Z", "RRULE:FREQ=DAILY"))
	d := DataRequest{Expand: qRange(t, "2027-01-01T00:00:00Z", "2027-01-11T00:00:00Z")}
	if _, err := Shape(daily, d, time.UTC, 10); err != nil {
		t.Fatalf("10 instances under a cap of 10: %v", err)
	}
	if _, err := Shape(daily, d, time.UTC, 9); !errors.Is(err, ErrTooManyInstances) {
		t.Errorf("10 instances under a cap of 9: err = %v, want ErrTooManyInstances", err)
	}
}

// An object pcb cannot expand is returned whole: never less than asked.
func TestShapeExpandKeepsAnObjectItCannotExpand(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270104T080000Z", "RRULE:FREQ=DAILY;BYHOUR=8,9"))
	out, err := Shape(data, DataRequest{Expand: qRange(t, "2027-01-04T00:00:00Z", "2027-01-06T00:00:00Z")}, time.UTC, 100)
	if err != nil || string(out) != string(data) {
		t.Errorf("Shape = %q, %v; want the object unchanged", out, err)
	}
}

// RFC 4791 §9.6.6: the master, and the overrides whose current or
// original time is in the range.
func TestShapeLimitRecurrenceSetKeepsTheOverridesThatTouchTheRange(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=WEEKLY;COUNT=10"),
		xEvent("RECURRENCE-ID:20270111T080000Z", "DTSTART:20270111T100000Z", "DTEND:20270111T110000Z", "SUMMARY:Later"),
		xEvent("RECURRENCE-ID:20270125T080000Z", "DTSTART:20270115T080000Z", "DTEND:20270115T090000Z", "SUMMARY:Pulled in"),
		xEvent("RECURRENCE-ID:20270301T080000Z", "DTSTART:20270301T100000Z", "DTEND:20270301T110000Z", "SUMMARY:Far"))
	got := sShape(t, data, DataRequest{Limit: qRange(t, "2027-01-11T00:00:00Z", "2027-01-26T00:00:00Z")}, time.UTC)
	var kept []string
	for _, l := range got {
		if strings.HasPrefix(l, "RECURRENCE-ID") || strings.HasPrefix(l, "RRULE") {
			kept = append(kept, l)
		}
	}
	sWant(t, kept, "RRULE:FREQ=WEEKLY;COUNT=10", "RECURRENCE-ID:20270111T080000Z", "RECURRENCE-ID:20270125T080000Z")
	// Moved out of the range, but its original time is in it.
	got = sShape(t, data, DataRequest{Limit: qRange(t, "2027-01-25T00:00:00Z", "2027-01-26T00:00:00Z")}, time.UTC)
	if !strings.Contains(strings.Join(got, "\n"), "SUMMARY:Pulled in") {
		t.Error("an override whose original time is in the range was dropped")
	}
}

// RFC 4791 §9.6.1 to §9.6.4: only the components and properties asked for.
func TestShapeCompKeepsWhatIsAskedFor(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270115T080000Z", "SUMMARY:Standup", "LOCATION:Room 1",
		"BEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT15M\r\nEND:VALARM"))
	d := DataRequest{Comp: &CompSelect{Name: "VCALENDAR", Props: []PropSelect{{Name: "VERSION"}},
		Comps: []CompSelect{{Name: "VEVENT", Props: []PropSelect{{Name: "UID"}, {Name: "summary"}, {Name: "LOCATION", NoValue: true}}}}}}
	sWant(t, sShape(t, data, d, time.UTC), "BEGIN:VCALENDAR", "VERSION:2.0",
		"BEGIN:VEVENT", "UID:u-x", "SUMMARY:Standup", "LOCATION:", "END:VEVENT", "END:VCALENDAR")
	d = DataRequest{Comp: &CompSelect{Name: "VCALENDAR", Comps: []CompSelect{{Name: "VEVENT", AllProps: true, AllComps: true}}}}
	sWant(t, sShape(t, data, d, time.UTC), "BEGIN:VCALENDAR",
		"BEGIN:VEVENT", "UID:u-x", "DTSTAMP:20261101T080000Z", "DTSTART:20270115T080000Z", "SUMMARY:Standup", "LOCATION:Room 1",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM", "END:VEVENT", "END:VCALENDAR")
}

func TestShapeExpandsBeforeItSelects(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270104T080000Z", "RRULE:FREQ=DAILY;COUNT=2", "SUMMARY:Daily"))
	d := DataRequest{Expand: qRange(t, "2027-01-04T00:00:00Z", "2027-01-06T00:00:00Z"),
		Comp: &CompSelect{Name: "VCALENDAR", Comps: []CompSelect{{Name: "VEVENT", Props: []PropSelect{{Name: "RECURRENCE-ID"}}}}}}
	sWant(t, sShape(t, data, d, time.UTC), "BEGIN:VCALENDAR",
		"BEGIN:VEVENT", "RECURRENCE-ID:20270104T080000Z", "END:VEVENT",
		"BEGIN:VEVENT", "RECURRENCE-ID:20270105T080000Z", "END:VEVENT", "END:VCALENDAR")
}

func TestShapeExpandFollowsTheZoneAcrossDST(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART;TZID=Europe/Paris:20270322T090000", "DTEND;TZID=Europe/Paris:20270322T093000", "RRULE:FREQ=WEEKLY;COUNT=2"))
	var ids []string
	for _, l := range sShape(t, data, DataRequest{Expand: qRange(t, "2027-03-01T00:00:00Z", "2027-04-01T00:00:00Z")}, time.UTC) {
		if strings.HasPrefix(l, "RECURRENCE-ID") || strings.HasPrefix(l, "DTSTART") {
			ids = append(ids, l)
		}
	}
	sWant(t, ids, "DTSTART:20270322T080000Z", "RECURRENCE-ID:20270322T080000Z", "DTSTART:20270329T070000Z", "RECURRENCE-ID:20270329T070000Z")
}

// What cannot be expanded is still cut to the components and properties
// asked for.
func TestShapeKeepsTheSelectionOfWhatItCannotExpand(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270104T080000Z", "RRULE:FREQ=DAILY;BYHOUR=8,9", "SUMMARY:Secret", "ATTENDEE:mailto:a@example.org"))
	d := DataRequest{Expand: qRange(t, "2027-01-04T00:00:00Z", "2027-01-06T00:00:00Z"),
		Comp: &CompSelect{Name: "VCALENDAR", Comps: []CompSelect{{Name: "VEVENT", Props: []PropSelect{{Name: "UID"}, {Name: "RRULE"}}}}}}
	sWant(t, sShape(t, data, d, time.UTC), "BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:u-x", "RRULE:FREQ=DAILY;BYHOUR=8,9", "END:VEVENT", "END:VCALENDAR")
}

// A DATE RECURRENCE-ID names the occurrence of that day of a timed series,
// at the series' time of day.
func TestShapeLimitPlacesADateRecurrenceIDAtTheSeriesTime(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270104T100000Z", "DTEND:20270104T110000Z", "RRULE:FREQ=DAILY;COUNT=5"),
		xEvent("RECURRENCE-ID;VALUE=DATE:20270105", "DTSTART:20270201T100000Z", "DTEND:20270201T110000Z", "SUMMARY:Moved"))
	got := sShape(t, data, DataRequest{Limit: qRange(t, "2027-01-05T09:30:00Z", "2027-01-05T10:30:00Z")}, time.UTC)
	if !strings.Contains(strings.Join(got, "\n"), "SUMMARY:Moved") {
		t.Error("the override of the 10:00 occurrence was dropped")
	}
	got = sShape(t, data, DataRequest{Limit: qRange(t, "2027-01-05T00:00:00Z", "2027-01-05T01:00:00Z")}, time.UTC)
	if strings.Contains(strings.Join(got, "\n"), "SUMMARY:Moved") {
		t.Error("the override was placed at midnight")
	}
}

// Without its master, the time an override replaces is unknown: it is kept.
func TestShapeLimitKeepsAnOverrideWithoutItsMaster(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("RECURRENCE-ID:20270105T100000Z", "DTSTART:20270301T100000Z", "DTEND:20270301T110000Z", "SUMMARY:Moved"))
	got := sShape(t, data, DataRequest{Limit: qRange(t, "2027-01-05T00:00:00Z", "2027-01-06T00:00:00Z")}, time.UTC)
	if !strings.Contains(strings.Join(got, "\n"), "SUMMARY:Moved") {
		t.Error("an override whose original time cannot be known was dropped")
	}
}
