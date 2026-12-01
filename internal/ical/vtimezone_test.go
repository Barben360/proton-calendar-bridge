package ical

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// zCal is a VCALENDAR holding one VTIMEZONE of tzid with the given
// observances (each a list of lines inside STANDARD or DAYLIGHT).
func zCal(tzid string, observances ...string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTIMEZONE\r\nTZID:" + tzid + "\r\n" + strings.Join(observances, "") +
		"END:VTIMEZONE\r\nEND:VCALENDAR\r\n")
}

func zObs(kind string, lines ...string) string {
	return "BEGIN:" + kind + "\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:" + kind + "\r\n"
}

// The European rules as Thunderbird and Apple write them.
var (
	euStandard = zObs("STANDARD", "DTSTART:19701025T030000", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", "TZOFFSETFROM:+0200",
		"TZOFFSETTO:+0100", "TZNAME:CET")
	euDaylight = zObs("DAYLIGHT", "DTSTART:19700329T020000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU", "TZOFFSETFROM:+0100",
		"TZOFFSETTO:+0200", "TZNAME:CEST")
)

// zWant checks the UTC offset (seconds) of loc at each RFC 3339 instant.
func zWant(t *testing.T, name string, loc *time.Location, offsets map[string]int) {
	t.Helper()
	for at, want := range offsets {
		if _, got := xInstant(t, at).In(loc).Zone(); got != want {
			t.Errorf("%s: offset at %s = %d, want %d", name, at, got, want)
		}
	}
}

func zZone(t *testing.T, data []byte) *time.Location {
	t.Helper()
	loc, err := Zone(data)
	if err != nil {
		t.Fatalf("Zone: %v", err)
	}
	return loc
}

// RFC 4791 §9.8: the VTIMEZONE's own rules, whatever its TZID names.
func TestZoneReadsTheRulesOfTheVTIMEZONE(t *testing.T) {
	t.Parallel()
	eu := map[string]int{
		"2027-01-15T12:00:00Z": 3600, "2027-07-01T12:00:00Z": 7200,
		"2027-03-28T00:59:59Z": 3600, "2027-03-28T01:00:00Z": 7200,
		"2027-10-31T00:59:59Z": 7200, "2027-10-31T01:00:00Z": 3600,
	}
	zWant(t, "a custom TZID", zZone(t, zCal("Customized Time Zone", euStandard, euDaylight)), eu)
	zWant(t, "a Windows name", zZone(t, zCal("W. Europe Standard Time", euStandard, euDaylight)), eu)
	zWant(t, "Outlook's 1601 start", zZone(t, zCal("Romance Standard Time",
		zObs("STANDARD", "DTSTART:16010101T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "RRULE:FREQ=YEARLY;BYDAY=-1SU;BYMONTH=10"),
		zObs("DAYLIGHT", "DTSTART:16010101T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "RRULE:FREQ=YEARLY;BYDAY=-1SU;BYMONTH=3"))), eu)
	// A known name with other rules: the rules win.
	zWant(t, "India", zZone(t, zCal("India Standard Time",
		zObs("STANDARD", "DTSTART:16010101T000000", "TZOFFSETFROM:+0530", "TZOFFSETTO:+0530"))), map[string]int{"2027-07-01T12:00:00Z": 5*3600 + 1800})
	zWant(t, "Europe/Paris at +03:00", zZone(t, zCal("Europe/Paris",
		zObs("STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0300", "TZOFFSETTO:+0300"))), map[string]int{"2027-07-01T12:00:00Z": 3 * 3600})
}

func TestZoneFollowsRuleChangesAndOldRuleForms(t *testing.T) {
	t.Parallel()
	// The United States' 2007 change, as two rules each ended by UNTIL.
	us := zZone(t, zCal("America/New_York",
		zObs("DAYLIGHT", "DTSTART:19870405T020000", "RRULE:FREQ=YEARLY;BYMONTH=4;BYDAY=1SU;UNTIL=20060402T070000Z", "TZOFFSETFROM:-0500", "TZOFFSETTO:-0400"),
		zObs("DAYLIGHT", "DTSTART:20070311T020000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=2SU", "TZOFFSETFROM:-0500", "TZOFFSETTO:-0400"),
		zObs("STANDARD", "DTSTART:19671029T020000", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU;UNTIL=20061029T060000Z", "TZOFFSETFROM:-0400", "TZOFFSETTO:-0500"),
		zObs("STANDARD", "DTSTART:20071104T020000", "RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU", "TZOFFSETFROM:-0400", "TZOFFSETTO:-0500")))
	zWant(t, "US", us, map[string]int{
		"2006-03-20T12:00:00Z": -5 * 3600, "2006-04-15T12:00:00Z": -4 * 3600, "2006-10-30T12:00:00Z": -5 * 3600,
		"2027-03-20T12:00:00Z": -4 * 3600, "2027-11-05T12:00:00Z": -4 * 3600, "2027-11-10T12:00:00Z": -5 * 3600,
	})
	// "The second Sunday" as a weekday and its possible days.
	old := zZone(t, zCal("Old form",
		zObs("DAYLIGHT", "DTSTART:20000312T020000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=SU;BYMONTHDAY=8,9,10,11,12,13,14", "TZOFFSETFROM:-0500", "TZOFFSETTO:-0400"),
		zObs("STANDARD", "DTSTART:20001105T020000", "RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU", "TZOFFSETFROM:-0400", "TZOFFSETTO:-0500")))
	zWant(t, "BYMONTHDAY", old, map[string]int{"2027-03-14T06:59:59Z": -5 * 3600, "2027-03-14T07:00:00Z": -4 * 3600})
	// Onsets listed by RDATE, no rule.
	listed := zZone(t, zCal("Listed",
		zObs("STANDARD", "DTSTART:20200101T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100"),
		zObs("DAYLIGHT", "DTSTART:20270601T000000", "RDATE:20280601T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200"),
		zObs("STANDARD", "DTSTART:20270901T000000", "RDATE:20280901T000000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100")))
	zWant(t, "RDATE", listed, map[string]int{"2028-07-01T00:00:00Z": 7200, "2028-10-01T00:00:00Z": 3600, "2029-07-01T00:00:00Z": 3600})
}

// Rules of a form no zone uses are read by the zone their TZID names, when
// Go knows it; else, and for a VTIMEZONE that is not valid, an error.
func TestZoneFallsBackToTheNameOrRefuses(t *testing.T) {
	t.Parallel()
	monthly := zObs("STANDARD", "DTSTART:19700101T000000", "RRULE:FREQ=MONTHLY", "TZOFFSETFROM:+0300", "TZOFFSETTO:+0300")
	zWant(t, "named", zZone(t, zCal("/mozilla.org/20050126_1/Europe/Paris", monthly)), map[string]int{"2027-07-01T12:00:00Z": 7200})
	for name, in := range map[string][]byte{
		"unknown name, unread rule": zCal("Mars/Olympus", monthly),
		"no observance":             zCal("Europe/Paris"),
		"no TZOFFSETTO":             zCal("Europe/Paris", zObs("STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0100")),
		"bad offset":                zCal("Europe/Paris", zObs("STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+2500")),
		"DTSTART in UTC":            zCal("Europe/Paris", zObs("STANDARD", "DTSTART:19700101T000000Z", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100")),
		"two VTIMEZONEs":            []byte(strings.Replace(string(zCal("A", euStandard)), "END:VCALENDAR", "BEGIN:VTIMEZONE\r\nTZID:B\r\n"+euStandard+"END:VTIMEZONE\r\nEND:VCALENDAR", 1)),
		"no VTIMEZONE":              []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"),
		"no TZID":                   []byte("BEGIN:VCALENDAR\r\nBEGIN:VTIMEZONE\r\n" + euStandard + "END:VTIMEZONE\r\nEND:VCALENDAR\r\n"),
		"bare VTIMEZONE":            []byte("BEGIN:VTIMEZONE\r\nTZID:Europe/Paris\r\n" + euStandard + "END:VTIMEZONE\r\n"),
		"not iCalendar":             []byte("Europe/Paris"),
	} {
		if loc, err := Zone(in); err == nil {
			t.Errorf("%s: Zone = %v, want an error", name, loc)
		}
	}
}

// The zone read from a VTIMEZONE places floating and all-day times.
func TestMatchInAZoneReadFromItsRules(t *testing.T) {
	t.Parallel()
	loc := zZone(t, zCal("Customized Time Zone", euStandard, euDaylight))
	allDay := qCal(xEvent("DTSTART;VALUE=DATE:20270715", "DTEND;VALUE=DATE:20270716"))
	// 2027-07-15 ends at 22:00 UTC in summer time.
	late := qEvents(CompFilter{Range: qRange(t, "2027-07-15T22:30:00Z", "2027-07-15T23:00:00Z")})
	if Match(allDay, late, loc) || !Match(allDay, late, time.UTC) {
		t.Error("the all-day event was not read in the zone of the rules")
	}
}

func TestZoneBeforeItsFirstOnsetAndCountedFromTheEnd(t *testing.T) {
	t.Parallel()
	// Before the first onset, the offset it starts from is in force.
	late := zZone(t, zCal("Late",
		zObs("DAYLIGHT", "DTSTART:20270601T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200"),
		zObs("STANDARD", "DTSTART:20270901T000000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100")))
	zWant(t, "before", late, map[string]int{"2026-01-01T00:00:00Z": 3600, "2027-07-01T00:00:00Z": 7200, "2027-10-01T00:00:00Z": 3600})
	// -2SU: the Sunday before the last one (2027-03-21).
	second := zZone(t, zCal("Second to last",
		zObs("DAYLIGHT", "DTSTART:20000319T020000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-2SU", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200"),
		zObs("STANDARD", "DTSTART:20001029T030000", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100")))
	zWant(t, "-2SU", second, map[string]int{"2027-03-21T00:59:59Z": 3600, "2027-03-21T01:00:00Z": 7200})
}

// TZif indexes names by a byte: many long names still make a zone, their
// offsets right.
func TestZoneWithManyNamedObservances(t *testing.T) {
	t.Parallel()
	var obs []string
	for y := 2000; y < 2060; y++ {
		obs = append(obs, zObs("STANDARD", "DTSTART:"+strconv.Itoa(y)+"0101T000000", "TZOFFSETFROM:+0100",
			"TZOFFSETTO:+01"+fmt.Sprintf("%02d", y-2000), "TZNAME:NAME-OF-YEAR-"+strconv.Itoa(y)))
	}
	zWant(t, "many", zZone(t, zCal("Many", obs...)), map[string]int{"2059-06-01T00:00:00Z": 3600 + 59*60, "2001-06-01T00:00:00Z": 3600 + 60})
}
