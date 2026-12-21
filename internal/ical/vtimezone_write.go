package ical

import (
	"errors"
	"strconv"
	"time"
)

// A VTIMEZONE written from a Go zone (RFC 5545 §3.6.5), for a calendar
// object pcb sends (an iMIP invitation), which must carry one for each
// TZID it uses. It covers a span: the zone's offset changes are taken
// from the year before it to the year after it. When each year has one
// change each way, on the same n-th (or last) weekday of the same month at
// the same local time, they are written as the two yearly rules calendar
// apps write; otherwise each change is its own observance. Either way the
// result is read back with Zone and compared with Go's zone over the span.

var (
	// errUnknownZone: Go does not know the zone named.
	errUnknownZone = errors.New("ical: unknown time zone")
	// errZoneSpan: the span ends before it starts.
	errZoneSpan = errors.New("ical: time zone span ends before it starts")
	// errZoneUnchecked: no VTIMEZONE written agrees with Go's zone once
	// read back (more changes in the span than Zone reads).
	errZoneUnchecked = errors.New("ical: no VTIMEZONE matching the zone over the span")
)

// VTimezone is the VTIMEZONE of the IANA zone tzid valid over [from, to].
func VTimezone(tzid string, from, to time.Time) (Component, error) {
	if tzid == "" || tzid == "Local" {
		return Component{}, errUnknownZone
	}
	loc, err := time.LoadLocation(tzid)
	if err != nil {
		return Component{}, errUnknownZone
	}
	return vtimezone(tzid, loc, from, to)
}

// shift is one change of a zone's UTC offset.
type shift struct {
	at       time.Time // the instant
	from, to int       // offsets before and after, seconds
	name     string    // the zone's abbreviation after
	daylight bool      // a DAYLIGHT observance, else STANDARD
}

// wall is the local time the change starts at, the offset before it.
func (s shift) wall() time.Time { return s.at.UTC().Add(time.Duration(s.from) * time.Second) }

func vtimezone(tzid string, loc *time.Location, from, to time.Time) (Component, error) {
	if to.Before(from) {
		return Component{}, errZoneSpan
	}
	first, last := from.In(loc).Year()-1, to.In(loc).Year()+1
	shifts := zoneShifts(time.Date(first, 1, 1, 0, 0, 0, 0, loc), time.Date(last+1, 1, 1, 0, 0, 0, 0, loc))
	if len(shifts) == 0 {
		name, off := from.In(loc).Zone()
		return vtimezoneOf(tzid, observanceOf("STANDARD", "19700101T000000", "", off, off, name)), nil
	}
	if c, ok := yearlyForm(tzid, shifts, first, last); ok && zoneAgrees(c, loc, from, to) {
		return c, nil
	}
	var obs []Component
	for _, s := range shifts {
		obs = append(obs, observanceOf(kindOf(s.daylight), s.wall().Format(localLayout), "", s.from, s.to, s.name))
	}
	c := vtimezoneOf(tzid, obs...)
	if !zoneAgrees(c, loc, from, to) {
		return Component{}, errZoneUnchecked
	}
	return c, nil
}

// zoneShifts lists the offset changes in [start, stop) of the zone of
// start. A change of name or DST flag alone is no change (nor is a year
// boundary Go's ZoneBounds may report). One between DST and standard
// time is DAYLIGHT when it raises the offset (Go flags Dublin's winter as
// DST); another is DAYLIGHT when Go flags the time after it as DST.
func zoneShifts(start, stop time.Time) []shift {
	var out []shift
	for t := start; ; {
		_, end := t.ZoneBounds()
		if end.IsZero() || !end.Before(stop) {
			return out
		}
		_, before := t.Zone()
		name, after := end.Zone()
		if before != after {
			daylight := end.IsDST()
			if t.IsDST() != end.IsDST() {
				daylight = after > before
			}
			out = append(out, shift{at: end, from: before, to: after, name: name, daylight: daylight})
		}
		t = end
	}
}

// yearlyForm writes the shifts as one STANDARD and one DAYLIGHT yearly
// rule, when every year from first to last has one shift each way between
// the same two offsets, each way on the same month, weekday of the month
// and local time.
func yearlyForm(tzid string, shifts []shift, first, last int) (Component, bool) {
	up := shifts[0].to > shifts[0].from
	var ways [2][]shift // [0] down (STANDARD), [1] up (DAYLIGHT)
	for i, s := range shifts {
		if (s.to > s.from) != (up == (i%2 == 0)) || s.from != shifts[i%2].from || s.to != shifts[i%2].to {
			return Component{}, false
		}
		w := 0
		if s.to > s.from {
			w = 1
		}
		ways[w] = append(ways[w], s)
	}
	var obs []Component
	for w, kind := range []string{"STANDARD", "DAYLIGHT"} {
		ss := ways[w]
		if len(ss) != last-first+1 {
			return Component{}, false
		}
		rule, ok := yearlyRule(ss, first)
		if !ok {
			return Component{}, false
		}
		obs = append(obs, observanceOf(kind, ss[0].wall().Format(localLayout), rule, ss[0].from, ss[0].to, ss[0].name))
	}
	return vtimezoneOf(tzid, obs...), true
}

// yearlyRule is the RRULE of shifts one a year from year first on, all on
// the same month, weekday, ordinal in the month (or last of it) and local
// time; the last of the month when both fit every year.
func yearlyRule(ss []shift, first int) (string, bool) {
	w0 := ss[0].wall()
	h0, m0, sec0 := w0.Clock()
	n0 := (w0.Day()-1)/7 + 1
	byN, byLast := true, true
	for i, s := range ss {
		w := s.wall()
		h, m, sec := w.Clock()
		if w.Year() != first+i || w.Month() != w0.Month() || w.Weekday() != w0.Weekday() || h != h0 || m != m0 || sec != sec0 {
			return "", false
		}
		byN = byN && (w.Day()-1)/7+1 == n0
		byLast = byLast && w.Day()+7 > time.Date(w.Year(), w.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	}
	var ordinal string
	switch {
	case byLast:
		ordinal = "-1"
	case byN:
		ordinal = strconv.Itoa(n0)
	default:
		return "", false
	}
	return "FREQ=YEARLY;BYMONTH=" + strconv.Itoa(int(w0.Month())) + ";BYDAY=" + ordinal + weekdayCode[w0.Weekday()], true
}

// weekdayCode is RFC 5545's two-letter code of a weekday.
var weekdayCode = [...]string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}

func kindOf(daylight bool) string {
	if daylight {
		return "DAYLIGHT"
	}
	return "STANDARD"
}

// observanceOf is a STANDARD or DAYLIGHT starting at local time dtstart,
// repeated by rrule (none when empty).
func observanceOf(kind, dtstart, rrule string, from, to int, name string) Component {
	c := Component{Name: kind, Items: []Item{{Prop: Property{Name: "DTSTART", Value: dtstart}}}}
	if rrule != "" {
		c.Items = append(c.Items, Item{Prop: Property{Name: "RRULE", Value: rrule}})
	}
	c.Items = append(c.Items,
		Item{Prop: Property{Name: "TZOFFSETFROM", Value: offsetName(from)}},
		Item{Prop: Property{Name: "TZOFFSETTO", Value: offsetName(to)}})
	if name != "" {
		c.Items = append(c.Items, Item{Prop: Property{Name: "TZNAME", Value: EscapeText(name)}})
	}
	return c
}

func vtimezoneOf(tzid string, observances ...Component) Component {
	c := Component{Name: "VTIMEZONE", Items: []Item{{Prop: Property{Name: "TZID", Value: tzid}}}}
	for i := range observances {
		c.Items = append(c.Items, Item{Comp: &observances[i]})
	}
	return c
}

// zoneAgrees reads c back with Zone, its TZID replaced by a name no zone
// has (so that Zone reads the observances, never Go's zone of that name),
// and reports whether it has loc's offset all over [from, to]: at from and
// at each change of either zone in the span.
func zoneAgrees(c Component, loc *time.Location, from, to time.Time) bool {
	probe := c.Clone()
	probe.Items[0].Prop.Value = "pcb self-check"
	cal := Component{Name: "VCALENDAR", Items: []Item{{Prop: Property{Name: "VERSION", Value: "2.0"}}, {Comp: &probe}}}
	back, err := Zone(cal.Bytes())
	if err != nil {
		return false
	}
	for _, z := range []*time.Location{loc, back} {
		for t := from; !t.After(to); {
			_, want := t.In(loc).Zone()
			if _, got := t.In(back).Zone(); got != want {
				return false
			}
			_, end := t.In(z).ZoneBounds()
			if end.IsZero() {
				break
			}
			t = end
		}
	}
	return true
}
