package ical

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// fbPeriods writes periods as "start/end TYPE" in UTC, for comparison.
func fbPeriods(ps []Period) string {
	var out []string
	for _, p := range ps {
		out = append(out, utcStamp(p.Start)+"/"+utcStamp(p.End)+" "+p.Type)
	}
	return strings.Join(out, "\n")
}

func fbBusy(t *testing.T, data []byte, r TimeRange, loc *time.Location) string {
	t.Helper()
	b, ok, err := Busy(data, r, loc, 100)
	if err != nil || !ok {
		t.Fatalf("Busy: ok %v, %v", ok, err)
	}
	return fbPeriods(b)
}

// January 2027, the range most cases ask about.
func fbJanuary(t *testing.T) TimeRange {
	return *qRange(t, "2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z")
}

func TestBusyFollowsTheFBTYPETableOfRFC4791(t *testing.T) {
	t.Parallel()
	const hour = "20270115T080000Z/20270115T090000Z"
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"no TRANSP, no STATUS", nil, hour + " BUSY"},
		{"OPAQUE", []string{"TRANSP:OPAQUE"}, hour + " BUSY"},
		{"CONFIRMED", []string{"STATUS:CONFIRMED"}, hour + " BUSY"},
		{"TENTATIVE", []string{"STATUS:TENTATIVE"}, hour + " BUSY-TENTATIVE"},
		{"tentative in any case", []string{"STATUS:tentative"}, hour + " BUSY-TENTATIVE"},
		{"an x-name status", []string{"STATUS:X-PENDING"}, hour + " BUSY"},
		{"CANCELLED", []string{"STATUS:CANCELLED"}, ""},
		{"TRANSPARENT", []string{"TRANSP:TRANSPARENT"}, ""},
		{"TRANSPARENT and TENTATIVE", []string{"TRANSP:TRANSPARENT", "STATUS:TENTATIVE"}, ""},
		{"transparent in any case", []string{"TRANSP:transparent"}, ""},
	} {
		lines := append([]string{"DTSTART:20270115T080000Z", "DTEND:20270115T090000Z"}, tc.lines...)
		if got := fbBusy(t, qCal(xEvent(lines...)), fbJanuary(t), time.UTC); got != tc.want {
			t.Errorf("%s: busy %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Each instance is read with its own component's TRANSP and STATUS.
func TestBusyReadsEachInstanceWithItsOwnComponent(t *testing.T) {
	t.Parallel()
	master := xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=WEEKLY;COUNT=4")
	data := qCal(master,
		// The second week cancelled, the third moved to the afternoon and tentative.
		xEvent("RECURRENCE-ID:20270111T080000Z", "DTSTART:20270111T080000Z", "DTEND:20270111T090000Z", "STATUS:CANCELLED"),
		xEvent("RECURRENCE-ID:20270118T080000Z", "DTSTART:20270118T140000Z", "DTEND:20270118T150000Z", "STATUS:TENTATIVE"))
	want := "20270104T080000Z/20270104T090000Z BUSY\n20270125T080000Z/20270125T090000Z BUSY\n20270118T140000Z/20270118T150000Z BUSY-TENTATIVE"
	if got := fbBusy(t, data, fbJanuary(t), time.UTC); got != want {
		t.Errorf("busy:\n%s\nwant:\n%s", got, want)
	}
	// A transparent master whose override is opaque: only the override is busy.
	data = qCal(xEvent("DTSTART:20270104T080000Z", "DTEND:20270104T090000Z", "RRULE:FREQ=WEEKLY;COUNT=4", "TRANSP:TRANSPARENT"),
		xEvent("RECURRENCE-ID:20270111T080000Z", "DTSTART:20270111T080000Z", "DTEND:20270111T090000Z", "TRANSP:OPAQUE"))
	if got := fbBusy(t, data, fbJanuary(t), time.UTC); got != "20270111T080000Z/20270111T090000Z BUSY" {
		t.Errorf("transparent master, opaque override: busy %q", got)
	}
}

func TestBusyIsCutToTheRange(t *testing.T) {
	t.Parallel()
	data := qCal(xEvent("DTSTART:20270115T080000Z", "DTEND:20270115T120000Z"))
	for _, tc := range []struct{ from, to, want string }{
		{"2027-01-15T09:00:00Z", "2027-01-15T10:00:00Z", "20270115T090000Z/20270115T100000Z BUSY"},
		{"2027-01-15T10:00:00Z", "", "20270115T100000Z/20270115T120000Z BUSY"},
		{"", "2027-01-15T09:00:00Z", "20270115T080000Z/20270115T090000Z BUSY"},
		{"2027-01-15T12:00:00Z", "2027-01-16T00:00:00Z", ""}, // ends where the range starts
		{"2027-01-14T00:00:00Z", "2027-01-15T08:00:00Z", ""}, // starts where the range ends
	} {
		if got := fbBusy(t, data, *qRange(t, tc.from, tc.to), time.UTC); got != tc.want {
			t.Errorf("[%s, %s): busy %q, want %q", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestBusyReadsAllDayAndFloatingTimesInTheZone(t *testing.T) {
	t.Parallel()
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Skip("no zoneinfo")
	}
	allDay := qCal(xEvent("DTSTART;VALUE=DATE:20270115", "DTEND;VALUE=DATE:20270116"))
	if got := fbBusy(t, allDay, fbJanuary(t), paris); got != "20270114T230000Z/20270115T230000Z BUSY" {
		t.Errorf("an all-day event in Paris: busy %q", got)
	}
	if got := fbBusy(t, allDay, fbJanuary(t), nil); got != "20270115T000000Z/20270116T000000Z BUSY" {
		t.Errorf("an all-day event, no zone: busy %q, want UTC", got)
	}
	floating := qCal(xEvent("DTSTART:20270115T080000", "DTEND:20270115T090000"))
	if got := fbBusy(t, floating, fbJanuary(t), paris); got != "20270115T070000Z/20270115T080000Z BUSY" {
		t.Errorf("a floating event in Paris: busy %q", got)
	}
}

// An event without length (a DATE-TIME DTSTART alone) holds no busy time.
func TestBusyOfAnEventWithoutLengthIsNone(t *testing.T) {
	t.Parallel()
	if got := fbBusy(t, qCal(xEvent("DTSTART:20270115T080000Z")), fbJanuary(t), time.UTC); got != "" {
		t.Errorf("busy %q, want none", got)
	}
}

func TestBusyOfWhatItCannotReadIsUnknown(t *testing.T) {
	t.Parallel()
	for name, data := range map[string][]byte{
		"not iCalendar": []byte("not a calendar"),
		"unknown TZID":  qCal(xEvent("DTSTART;TZID=Mars/Olympus:20270115T080000", "DTEND;TZID=Mars/Olympus:20270115T090000")),
		"RDATE":         qCal(xEvent("DTSTART:20270115T080000Z", "DTEND:20270115T090000Z", "RDATE:20270116T080000Z")),
	} {
		b, ok, err := Busy(data, fbJanuary(t), time.UTC, 100)
		if ok || err != nil || b != nil {
			t.Errorf("%s: busy %v, ok %v, err %v; want unknown", name, b, ok, err)
		}
	}
}

func TestBusyPastItsCapIsTooManyInstances(t *testing.T) {
	t.Parallel()
	daily := qCal(xEvent("DTSTART:20270101T080000Z", "DTEND:20270101T090000Z", "RRULE:FREQ=DAILY"))
	if _, _, err := Busy(daily, fbJanuary(t), time.UTC, 30); !errors.Is(err, ErrTooManyInstances) {
		t.Errorf("31 instances, cap 30: err %v, want ErrTooManyInstances", err)
	}
	if b, ok, err := Busy(daily, fbJanuary(t), time.UTC, 31); err != nil || !ok || len(b) != 31 {
		t.Errorf("31 instances, cap 31: %d periods, ok %v, err %v", len(b), ok, err)
	}
	// A transparent series is not expanded at all.
	free := qCal(xEvent("DTSTART:20270101T080000Z", "DTEND:20270101T090000Z", "RRULE:FREQ=DAILY", "TRANSP:TRANSPARENT"))
	if b, ok, err := Busy(free, TimeRange{}, time.UTC, 30); err != nil || !ok || len(b) != 0 {
		t.Errorf("an endless transparent series: %d periods, ok %v, err %v", len(b), ok, err)
	}
}

func TestCoalesceMergesPeriodsOfOneType(t *testing.T) {
	t.Parallel()
	at := func(h int) time.Time { return time.Date(2027, 1, 15, h, 0, 0, 0, time.UTC) }
	got := Coalesce([]Period{
		{Start: at(13), End: at(14), Type: FBBusy},
		{Start: at(8), End: at(10), Type: FBBusy},
		{Start: at(9), End: at(11), Type: FBBusy},       // overlaps 8-10
		{Start: at(11), End: at(12), Type: FBBusy},      // touches 8-11
		{Start: at(9), End: at(10), Type: FBBusy},       // inside, a duplicate
		{Start: at(10), End: at(13), Type: FBTentative}, // another type: kept apart
		{Start: at(12), End: at(15), Type: FBTentative},
	})
	want := "20270115T080000Z/20270115T120000Z BUSY\n20270115T100000Z/20270115T150000Z BUSY-TENTATIVE\n" +
		"20270115T130000Z/20270115T140000Z BUSY"
	if fbPeriods(got) != want {
		t.Errorf("coalesced:\n%s\nwant:\n%s", fbPeriods(got), want)
	}
}

func TestFreeBusyCalendarIsOneVFREEBUSY(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	at := func(h int) time.Time { return time.Date(2027, 1, 15, h, 0, 0, 0, time.UTC) }
	busy := []Period{
		{Start: at(14), End: at(15), Type: FBTentative},
		{Start: at(8), End: at(9), Type: FBBusy},
		{Start: at(9), End: at(10), Type: FBBusy},
	}
	got := sLines(t, FreeBusyCalendar(busy, fbJanuary(t), now, "fb@x"))
	sWant(t, got, "BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:"+prodID, "BEGIN:VFREEBUSY", "UID:fb@x", "DTSTAMP:20270102T020405Z",
		"DTSTART:20270101T000000Z", "DTEND:20270201T000000Z",
		"FREEBUSY:20270115T080000Z/20270115T100000Z", "FREEBUSY;FBTYPE=BUSY-TENTATIVE:20270115T140000Z/20270115T150000Z",
		"END:VFREEBUSY", "END:VCALENDAR")
	// An open range leaves its bound out; no busy time, no FREEBUSY.
	got = sLines(t, FreeBusyCalendar(nil, *qRange(t, "2027-01-01T00:00:00Z", ""), now, "fb@x"))
	sWant(t, got, "BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:"+prodID, "BEGIN:VFREEBUSY", "UID:fb@x", "DTSTAMP:20270102T020405Z",
		"DTSTART:20270101T000000Z", "END:VFREEBUSY", "END:VCALENDAR")
}
