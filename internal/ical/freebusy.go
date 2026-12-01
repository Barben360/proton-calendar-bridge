package ical

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// The busy time a CalDAV free-busy-query returns (RFC 4791 §7.10): each
// object's busy periods (Busy), then one VFREEBUSY of them all
// (FreeBusyCalendar).

// The FBTYPEs a VEVENT gives (RFC 4791 §7.10's table, RFC 5545 §3.2.9).
const (
	FBBusy      = "BUSY"
	FBTentative = "BUSY-TENTATIVE"
)

// Period is a busy period [Start, End) of FBTYPE Type.
type Period struct {
	Start, End time.Time
	Type       string
}

// Busy lists the busy periods of the object data's VEVENTs in r, each cut
// to r, by RFC 4791 §7.10's table: an instance whose TRANSP is TRANSPARENT
// or whose STATUS is CANCELLED is free, TENTATIVE is BUSY-TENTATIVE, any
// other status BUSY. An instance is read with its own component's
// properties: an override's, else the master's. An instance without
// length holds no busy time. Floating and all-day times are read in loc
// (nil: UTC). ok is false when the object's times cannot be read (it does
// not parse, a TZID or recurrence Expand refuses): its busy time is
// unknown. More than max instances of one VEVENT in r is
// ErrTooManyInstances.
func Busy(data []byte, r TimeRange, loc *time.Location, max int) (busy []Period, ok bool, err error) {
	top, err := Parse(data)
	if err != nil || len(top) != 1 || !strings.EqualFold(top[0].Name, "VCALENDAR") {
		return nil, false, nil //nolint:nilerr // an object that does not parse has unknown busy time, not a failed report
	}
	if loc == nil {
		loc = time.UTC
	}
	m := matcher{loc: loc}
	cal := top[0]
	from, to := r.bounds()
	for _, ev := range cal.Subs("VEVENT") {
		typ, isBusy := busyType(ev)
		if !isBusy {
			continue
		}
		occ, truncated, ok := m.instances(cal, ev, r, max)
		switch {
		case !ok:
			return nil, false, nil
		case truncated:
			return nil, true, ErrTooManyInstances
		}
		for _, o := range occ {
			if s, e := later(o.Start, from), earlier(o.End, to); e.After(s) {
				busy = append(busy, Period{Start: s, End: e, Type: typ})
			}
		}
	}
	return busy, true, nil
}

// busyType is the FBTYPE of a VEVENT's instances, isBusy false when they
// are free (RFC 4791 §7.10).
func busyType(ev Component) (typ string, isBusy bool) {
	if p, ok := ev.Get("TRANSP"); ok && strings.EqualFold(strings.TrimSpace(p.Value), "TRANSPARENT") {
		return "", false
	}
	status := ""
	if p, ok := ev.Get("STATUS"); ok {
		status = strings.ToUpper(strings.TrimSpace(p.Value))
	}
	switch status {
	case "CANCELLED":
		return "", false
	case "TENTATIVE":
		return FBTentative, true
	}
	return FBBusy, true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Coalesce merges the periods of one type that overlap or touch (RFC 4791
// §7.10: no duplicate, consecutive periods coalesced; periods of different
// types may overlap), sorted by start, then BUSY before BUSY-TENTATIVE.
func Coalesce(busy []Period) []Period {
	sorted := slices.Clone(busy)
	slices.SortFunc(sorted, func(a, b Period) int {
		return cmp.Or(strings.Compare(a.Type, b.Type), a.Start.Compare(b.Start))
	})
	var out []Period
	for _, p := range sorted {
		if n := len(out); n > 0 && out[n-1].Type == p.Type && !p.Start.After(out[n-1].End) {
			out[n-1].End = later(out[n-1].End, p.End)
			continue
		}
		out = append(out, p)
	}
	slices.SortStableFunc(out, func(a, b Period) int {
		return cmp.Or(a.Start.Compare(b.Start), strings.Compare(a.Type, b.Type))
	})
	return out
}

// FreeBusyCalendar is the answer of a free-busy-query (RFC 4791 §7.10): a
// VCALENDAR holding one VFREEBUSY, stamped now, with uid, r's bounds as
// DTSTART and DTEND (an open bound left out) and a FREEBUSY per period of
// busy once coalesced, all in UTC; no busy time is no FREEBUSY.
func FreeBusyCalendar(busy []Period, r TimeRange, now time.Time, uid string) []byte {
	fb := Component{Name: "VFREEBUSY"}
	fb.add(Property{Name: "UID", Value: EscapeText(uid)})
	fb.add(Property{Name: "DTSTAMP", Value: utcStamp(now)})
	if !r.Start.IsZero() {
		fb.add(Property{Name: "DTSTART", Value: utcStamp(r.Start)})
	}
	if !r.End.IsZero() {
		fb.add(Property{Name: "DTEND", Value: utcStamp(r.End)})
	}
	for _, p := range Coalesce(busy) {
		params := ""
		if p.Type != FBBusy {
			params = ";FBTYPE=" + p.Type
		}
		fb.add(Property{Name: "FREEBUSY", Params: params, Value: utcStamp(p.Start) + "/" + utcStamp(p.End)})
	}
	cal := Component{Name: "VCALENDAR"}
	cal.add(Property{Name: "VERSION", Value: "2.0"})
	cal.add(Property{Name: "PRODID", Value: prodID})
	cal.Items = append(cal.Items, Item{Comp: &fb})
	return cal.Bytes()
}

func utcStamp(t time.Time) string { return t.UTC().Format("20060102T150405Z") }
