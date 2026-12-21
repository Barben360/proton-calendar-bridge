package ical

import (
	"strings"
	"testing"
	"time"
)

// vtzBack reads a written VTIMEZONE back with Zone, its TZID replaced by a
// name no zone has: Zone then goes by the observances written, never by
// Go's zone of that name (its fallback for rules it does not read).
func vtzBack(t *testing.T, c Component) *time.Location {
	t.Helper()
	probe := c.Clone()
	for i, it := range probe.Items {
		if it.Comp == nil && strings.EqualFold(it.Prop.Name, "TZID") {
			probe.Items[i].Prop.Value = "pcb test zone"
		}
	}
	cal := Component{Name: "VCALENDAR", Items: []Item{{Prop: Property{Name: "VERSION", Value: "2.0"}}, {Comp: &probe}}}
	loc, err := Zone(cal.Bytes())
	if err != nil {
		t.Fatalf("Zone(written VTIMEZONE): %v\n%s", err, c.Bytes())
	}
	return loc
}

// vtzSame checks that back has want's UTC offset at every hour of [from,
// to], and on both sides of each of want's transitions in it.
func vtzSame(t *testing.T, name string, want, back *time.Location, from, to time.Time) {
	t.Helper()
	check := func(at time.Time) bool {
		_, w := at.In(want).Zone()
		_, g := at.In(back).Zone()
		if w != g {
			t.Errorf("%s: offset at %s = %d, want %d", name, at.UTC().Format(time.RFC3339), g, w)
		}
		return w == g
	}
	for h := from; !h.After(to); h = h.Add(time.Hour) {
		if !check(h) {
			return
		}
	}
	for at := from; ; {
		_, end := at.In(want).ZoneBounds()
		if end.IsZero() || end.After(to) {
			return
		}
		if !check(end) || !check(end.Add(-time.Second)) {
			return
		}
		at = end
	}
}

// vtzObservances lists the STANDARD and DAYLIGHT of c, each as its kind
// and its properties' unfolded lines.
func vtzObservances(c Component) [][]string {
	var out [][]string
	for _, it := range c.Items {
		if it.Comp == nil {
			continue
		}
		o := []string{it.Comp.Name}
		for _, p := range it.Comp.Props() {
			o = append(o, p.Line())
		}
		out = append(out, o)
	}
	return out
}

func vtzHas(o []string, line string) bool {
	for _, l := range o {
		if l == line {
			return true
		}
	}
	return false
}

func vtzDate(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func TestVTimezoneMatchesGo(t *testing.T) {
	t.Parallel()
	from, to := vtzDate(2026, 1, 1), vtzDate(2028, 12, 31)
	for _, tzid := range []string{"Europe/Paris", "America/New_York", "Australia/Sydney", "Asia/Kolkata", "Pacific/Chatham"} {
		c, err := VTimezone(tzid, from, to)
		if err != nil {
			t.Errorf("VTimezone(%s): %v", tzid, err)
			continue
		}
		if !strings.EqualFold(c.Name, "VTIMEZONE") {
			t.Errorf("%s: component %s, want VTIMEZONE", tzid, c.Name)
		}
		if p, ok := c.Get("TZID"); !ok || p.Line() != "TZID:"+tzid {
			t.Errorf("%s: TZID line %q, want %q", tzid, p.Line(), "TZID:"+tzid)
		}
		goZone, err := time.LoadLocation(tzid)
		if err != nil {
			t.Fatal(err)
		}
		vtzSame(t, tzid, goZone, vtzBack(t, c), from, to)
	}
}

func TestVTimezoneZoneThatChangedRules(t *testing.T) {
	t.Parallel()
	// Brazil dropped DST in 2019: the last change is February 2019.
	from, to := vtzDate(2018, 1, 1), vtzDate(2020, 12, 31)
	c, err := VTimezone("America/Sao_Paulo", from, to)
	if err != nil {
		t.Fatalf("VTimezone: %v", err)
	}
	goZone, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	vtzSame(t, "America/Sao_Paulo", goZone, vtzBack(t, c), from, to)
	// No yearly rule holds over the years scanned: each change is written,
	// the one to summer time (-02) as DAYLIGHT.
	for _, o := range vtzObservances(c) {
		for _, l := range o {
			if strings.HasPrefix(l, "RRULE") {
				t.Errorf("a rule for a zone whose rules changed: %v", o)
			}
		}
		if daylight := vtzHas(o, "TZOFFSETTO:-0200"); daylight != (o[0] == "DAYLIGHT") {
			t.Errorf("observance of the wrong kind: %v", o)
		}
	}
}

func TestVTimezoneUnknownZone(t *testing.T) {
	t.Parallel()
	from, to := vtzDate(2026, 1, 1), vtzDate(2028, 12, 31)
	for _, tzid := range []string{"Mars/Olympus", "", "Local"} {
		if _, err := VTimezone(tzid, from, to); err == nil {
			t.Errorf("VTimezone(%q): no error", tzid)
		}
	}
	if _, err := VTimezone("Europe/Paris", to, from); err == nil {
		t.Error("a span that ends before it starts: no error")
	}
}

// The yearly rules calendar apps write, and one STANDARD for a zone
// without DST.
func TestVTimezoneWritesYearlyRules(t *testing.T) {
	t.Parallel()
	from, to := vtzDate(2026, 1, 1), vtzDate(2028, 12, 31)
	cases := []struct {
		tzid string
		want [][]string // per observance: its kind then lines it must hold
	}{
		{"Europe/Paris", [][]string{
			{"STANDARD", "DTSTART:20251026T030000", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "TZNAME:CET"},
			{"DAYLIGHT", "DTSTART:20250330T020000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "TZNAME:CEST"},
		}},
		{"America/New_York", [][]string{
			{"STANDARD", "RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU", "TZOFFSETFROM:-0400", "TZOFFSETTO:-0500"},
			{"DAYLIGHT", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=2SU", "TZOFFSETFROM:-0500", "TZOFFSETTO:-0400"},
		}},
		{"Australia/Sydney", [][]string{
			{"STANDARD", "RRULE:FREQ=YEARLY;BYMONTH=4;BYDAY=1SU", "TZOFFSETFROM:+1100", "TZOFFSETTO:+1000"},
			{"DAYLIGHT", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=1SU", "TZOFFSETFROM:+1000", "TZOFFSETTO:+1100"},
		}},
		{"Asia/Kolkata", [][]string{{"STANDARD", "TZOFFSETFROM:+0530", "TZOFFSETTO:+0530"}}},
	}
	for _, tc := range cases {
		c, err := VTimezone(tc.tzid, from, to)
		if err != nil {
			t.Errorf("VTimezone(%s): %v", tc.tzid, err)
			continue
		}
		got := vtzObservances(c)
		if len(got) != len(tc.want) {
			t.Errorf("%s: %d observances, want %d:\n%s", tc.tzid, len(got), len(tc.want), c.Bytes())
			continue
		}
		for i, want := range tc.want {
			if got[i][0] != want[0] {
				t.Errorf("%s: observance %d is %s, want %s", tc.tzid, i, got[i][0], want[0])
			}
			for _, l := range want[1:] {
				if !vtzHas(got[i], l) {
					t.Errorf("%s: %s lacks %q: %v", tc.tzid, want[0], l, got[i])
				}
			}
		}
	}
}

// vtzSynthetic is a zone built from transitions at the given UTC instants,
// alternating between the offsets std and dst (seconds), starting on std.
func vtzSynthetic(t *testing.T, std, dst int, at []time.Time) *time.Location {
	t.Helper()
	var ts []transition
	from := std
	for i, a := range at {
		typ := zoneType{offset: dst, dst: true, name: "SDT"}
		if i%2 == 1 {
			typ = zoneType{offset: std, name: "SST"}
		}
		ts = append(ts, transition{at: a.Unix(), from: from, typ: typ})
		from = typ.offset
	}
	loc, err := time.LoadLocationFromTZData("Test/Synthetic", tzif(ts))
	if err != nil {
		t.Fatalf("synthetic zone: %v", err)
	}
	return loc
}

// lastWeekday is the last wd of month m in year y.
func lastWeekday(y int, m time.Month, wd time.Weekday) int {
	last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC)
	return last.Day() - (int(last.Weekday())-int(wd)+7)%7
}

// A rule on another weekday than Sunday keeps its weekday (Egypt's last
// Fridays, for one).
func TestVTimezoneRuleOnAnotherWeekday(t *testing.T) {
	t.Parallel()
	const std, dst = 2 * 3600, 3 * 3600
	var at []time.Time
	for y := 2020; y <= 2035; y++ {
		// Last Friday of April at 00:00 standard, last Friday of October
		// at 00:00 daylight time.
		at = append(at,
			time.Date(y, time.April, lastWeekday(y, time.April, time.Friday), 0, 0, 0, 0, time.UTC).Add(-std*time.Second),
			time.Date(y, time.October, lastWeekday(y, time.October, time.Friday), 0, 0, 0, 0, time.UTC).Add(-dst*time.Second))
	}
	loc := vtzSynthetic(t, std, dst, at)
	from, to := vtzDate(2026, 1, 1), vtzDate(2028, 12, 31)
	c, err := vtimezone("Test/Synthetic", loc, from, to)
	if err != nil {
		t.Fatalf("vtimezone: %v", err)
	}
	vtzSame(t, "last Fridays", loc, vtzBack(t, c), from, to)
	got := vtzObservances(c)
	if len(got) != 2 || !vtzHas(got[0], "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1FR") || !vtzHas(got[1], "RRULE:FREQ=YEARLY;BYMONTH=4;BYDAY=-1FR") {
		t.Errorf("want two yearly rules on the last Friday, got:\n%s", c.Bytes())
	}
}

// Changes on no fixed weekday of the month (a lunar calendar's) are each
// written; too many of them to write a VTIMEZONE pcb can check is an error.
func TestVTimezoneIrregularChanges(t *testing.T) {
	t.Parallel()
	const std, dst = 3600, 0
	var at []time.Time
	for y := 2020; y <= 2060; y++ {
		start := time.Date(y, time.March, 1, 2, 0, 0, 0, time.UTC).AddDate(0, 0, -11*(y-2020)%30)
		at = append(at, start.Add(-std*time.Second), start.AddDate(0, 0, 30).Add(-dst*time.Second))
	}
	loc := vtzSynthetic(t, std, dst, at)
	from, to := vtzDate(2026, 1, 1), vtzDate(2028, 12, 31)
	c, err := vtimezone("Test/Synthetic", loc, from, to)
	if err != nil {
		t.Fatalf("vtimezone: %v", err)
	}
	vtzSame(t, "irregular", loc, vtzBack(t, c), from, to)
	for _, o := range vtzObservances(c) {
		if !strings.HasPrefix(o[1], "DTSTART:") || len(o) != 5 {
			t.Errorf("want DTSTART, two offsets and TZNAME, no rule: %v", o)
		}
		// The zone flags its lower offset as DST, as Go does Dublin's
		// winter: the higher one is still the DAYLIGHT.
		if daylight := vtzHas(o, "TZOFFSETTO:+0100"); daylight != (o[0] == "DAYLIGHT") {
			t.Errorf("observance of the wrong kind: %v", o)
		}
	}
	// Two changes a year: 72 of them in the years scanned overflow what
	// Zone reads (64 observances), so the result cannot be checked.
	if _, err := vtimezone("Test/Synthetic", loc, vtzDate(2021, 1, 1), vtzDate(2054, 12, 31)); err == nil {
		t.Error("no error for a VTIMEZONE Zone cannot read back")
	}
}
