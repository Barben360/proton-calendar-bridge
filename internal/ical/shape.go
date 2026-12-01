package ical

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// The calendar data a CalDAV report returns (RFC 4791 §9.6): the object
// expanded into its instances, or limited to the overrides that touch a
// range, then cut to the components and properties asked for. Like Match,
// Shape never returns less than asked: an object it cannot expand or limit
// is returned whole.

// DataRequest is a report's calendar-data: Expand (§9.6.5) or Limit
// (§9.6.6), then Comp (§9.6.1, nil: every component and property).
// limit-freebusy-set has nothing to act on: pcb serves no VFREEBUSY.
type DataRequest struct {
	Comp   *CompSelect
	Expand *TimeRange
	Limit  *TimeRange
}

// CompSelect is a comp (§9.6.1): the component Name keeps its properties
// (AllProps, or those Props names) and its components (AllComps, whole, or
// those Comps names, each by its own selection).
type CompSelect struct {
	Name     string
	AllProps bool
	Props    []PropSelect
	AllComps bool
	Comps    []CompSelect
}

// PropSelect is a prop (§9.6.4): NoValue keeps the name and parameters
// only.
type PropSelect struct {
	Name    string
	NoValue bool
}

// ErrTooManyInstances is Shape's answer to an expansion of more than its
// cap of instances in one object.
var ErrTooManyInstances = errors.New("ical: the expansion holds too many instances")

// Shape returns the object data (a VCALENDAR) as d asks, floating and
// all-day times read in loc, at most max instances when expanded. An
// object it cannot expand or limit keeps its whole recurrence set, still
// cut to d.Comp.
func Shape(data []byte, d DataRequest, loc *time.Location, max int) ([]byte, error) {
	if d.Comp == nil && d.Expand == nil && d.Limit == nil {
		return data, nil
	}
	top, err := Parse(data)
	if err != nil || len(top) != 1 || !strings.EqualFold(top[0].Name, "VCALENDAR") {
		return data, nil //nolint:nilerr // what does not parse is served whole, as it is (never less than asked)
	}
	if loc == nil {
		loc = time.UTC
	}
	cal, changed := top[0], false
	switch {
	case d.Expand != nil:
		expanded, ok, err := expandCalendar(cal, *d.Expand, loc, max)
		if err != nil {
			return nil, err
		}
		if ok {
			cal, changed = expanded, true
		}
	case d.Limit != nil:
		if limited, ok := limitCalendar(cal, *d.Limit, loc); ok {
			cal, changed = limited, true
		}
	}
	if d.Comp != nil {
		cal, changed = selectComp(cal, *d.Comp), true
	}
	if !changed {
		return data, nil
	}
	return cal.Bytes(), nil
}

// seriesOf splits cal's VEVENTs into the master (Name "" when gone) and its
// overrides.
func seriesOf(cal Component) (master Component, overrides []Component) {
	for _, ev := range cal.Subs("VEVENT") {
		if _, ok := ev.Get("RECURRENCE-ID"); ok {
			overrides = append(overrides, ev)
		} else if master.Name == "" {
			master = ev
		}
	}
	return master, overrides
}

// expandCalendar is cal with its VEVENTs replaced by their instances that
// overlap r, sorted by start, and no VTIMEZONE; ok false when they cannot
// be expanded.
func expandCalendar(cal Component, r TimeRange, loc *time.Location, max int) (Component, bool, error) {
	m := matcher{loc: loc}
	type instance struct {
		start time.Time
		comp  Component
	}
	var all []instance
	for _, ev := range cal.Subs("VEVENT") {
		occ, truncated, ok := m.instances(cal, ev, r, max)
		if !ok {
			return Component{}, false, nil
		}
		if truncated {
			return Component{}, false, ErrTooManyInstances
		}
		_, recurring := ev.Get("RRULE")
		for _, o := range occ {
			c, ok := instanceOf(ev, o, recurring, loc)
			if !ok {
				return Component{}, false, nil
			}
			all = append(all, instance{start: o.Start, comp: c})
		}
		if len(all) > max {
			return Component{}, false, ErrTooManyInstances
		}
	}
	slices.SortStableFunc(all, func(a, b instance) int { return a.start.Compare(b.start) })
	out := Component{Name: cal.Name}
	for _, it := range cal.Items {
		switch {
		case it.Comp == nil:
			out.Items = append(out.Items, it)
		case !strings.EqualFold(it.Comp.Name, "VEVENT") && !strings.EqualFold(it.Comp.Name, "VTIMEZONE"):
			out.Items = append(out.Items, Item{Comp: new(it.Comp.Clone())})
		}
	}
	for i := range all {
		out.Items = append(out.Items, Item{Comp: &all[i].comp})
	}
	return out, true, nil
}

// instanceOf is the component of occurrence o of ev, without recurrence
// properties and with every TZID time in UTC (§9.6.5): an override as
// written, a master at o's times, with o's RECURRENCE-ID when recurring.
func instanceOf(ev Component, o Occurrence, recurring bool, loc *time.Location) (Component, bool) {
	c := ev.Clone()
	_, override := ev.Get("RECURRENCE-ID")
	_, hasEnd := ev.Get("DTEND")
	kept := c.Items[:0:0]
	for _, it := range c.Items {
		if it.Comp != nil {
			kept = append(kept, it)
			continue
		}
		name := strings.ToUpper(it.Prop.Name)
		switch {
		case name == "RRULE" || name == "RDATE" || name == "EXRULE" || name == "EXDATE":
			continue
		case !override && (name == "DTSTART" || name == "DTEND"):
			at := o.Start
			if name == "DTEND" {
				at = o.End
			}
			kept = append(kept, Item{Prop: occurrenceTime(name, at, o, loc)})
			if recurring && (name == "DTEND" || !hasEnd) {
				kept = append(kept, Item{Prop: occurrenceTime("RECURRENCE-ID", *o.RecurrenceID, o, loc)})
			}
			continue
		}
		p, ok := tzidToUTC(it.Prop, loc)
		if !ok {
			return Component{}, false
		}
		kept = append(kept, Item{Prop: p})
	}
	c.Items = kept
	return c, true
}

// occurrenceTime writes t, a time of occurrence o, in the series' form: a
// DATE, a floating local time (both read in loc, as Expand placed them),
// or UTC.
func occurrenceTime(name string, t time.Time, o Occurrence, loc *time.Location) Property {
	switch {
	case o.AllDay:
		return Property{Name: name, Params: ";VALUE=DATE", Value: t.In(loc).Format(dateLayout)}
	case o.Floating:
		return Property{Name: name, Value: t.In(loc).Format(localLayout)}
	}
	return Property{Name: name, Value: t.UTC().Format(localLayout) + "Z"}
}

// tzidToUTC is p with a TZID DATE-TIME value (several, comma-separated)
// written in UTC; any other property as it is. ok is false for a TZID
// time that cannot be placed.
func tzidToUTC(p Property, loc *time.Location) (Property, bool) {
	if _, ok := param(p.Params, "TZID"); !ok {
		return p, true
	}
	var values []string
	for v := range strings.SplitSeq(p.Value, ",") {
		s, r := parseStamp(p, v, loc)
		if r != nil || s.date {
			return Property{}, false
		}
		values = append(values, s.instant().UTC().Format(localLayout)+"Z")
	}
	var params []string
	for _, kv := range splitParams(p.Params) {
		if k, _, _ := strings.Cut(kv, "="); !strings.EqualFold(k, "TZID") && !strings.EqualFold(k, "VALUE") {
			params = append(params, ";"+kv)
		}
	}
	return Property{Name: p.Name, Params: strings.Join(params, ""), Value: strings.Join(values, ",")}, true
}

// limitCalendar is cal keeping, of its VEVENTs, the master and the
// overrides whose current or original times overlap r (§9.6.6); ok false
// when one cannot be read.
func limitCalendar(cal Component, r TimeRange, loc *time.Location) (Component, bool) {
	from, to := r.bounds()
	master, _ := seriesOf(cal)
	var tm *timing
	if master.Name != "" {
		t, refusal := readTiming(master, loc)
		if refusal != nil {
			return Component{}, false
		}
		tm = &t
	}
	out := Component{Name: cal.Name}
	for _, it := range cal.Items {
		if it.Comp != nil && strings.EqualFold(it.Comp.Name, "VEVENT") {
			if _, override := it.Comp.Get("RECURRENCE-ID"); override {
				touches, ok := overrideTouches(*it.Comp, tm, from, to, loc)
				if !ok {
					return Component{}, false
				}
				if !touches {
					continue
				}
			}
		}
		out.Items = append(out.Items, it)
	}
	return out, true
}

// overrideTouches: the override's own time, or the time of the occurrence
// it replaces (the master's length at its RECURRENCE-ID, a DATE one at the
// master's time of day), overlaps [from, to). Without the master that time
// is unknown: the override touches.
func overrideTouches(c Component, master *timing, from, to time.Time, loc *time.Location) (touches, ok bool) {
	own, rid, refusal := readOverride(c, loc)
	if refusal != nil {
		return false, false
	}
	if overlaps(own, from, to) || master == nil {
		return true, true
	}
	var wall time.Time
	switch {
	case master.start.date:
		wall = time.Date(rid.wall.Year(), rid.wall.Month(), rid.wall.Day(), 0, 0, 0, 0, time.UTC)
	case rid.date:
		h, m, s := master.start.wall.Clock()
		wall = time.Date(rid.wall.Year(), rid.wall.Month(), rid.wall.Day(), h, m, s, 0, time.UTC)
	default:
		at := rid.instant().In(master.start.frame)
		wall = time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), 0, time.UTC)
	}
	return overlaps(master.occurrence(wall), from, to), true
}

// selectComp is c cut to s: its properties and components as s names them.
func selectComp(c Component, s CompSelect) Component {
	out := Component{Name: c.Name}
	for _, it := range c.Items {
		if it.Comp == nil {
			if s.AllProps {
				out.Items = append(out.Items, it)
				continue
			}
			for _, ps := range s.Props {
				if strings.EqualFold(ps.Name, it.Prop.Name) {
					p := it.Prop
					if ps.NoValue {
						p.Value = ""
					}
					out.Items = append(out.Items, Item{Prop: p})
					break
				}
			}
			continue
		}
		if s.AllComps {
			out.Items = append(out.Items, Item{Comp: new(it.Comp.Clone())})
			continue
		}
		for _, cs := range s.Comps {
			if strings.EqualFold(cs.Name, it.Comp.Name) {
				out.Items = append(out.Items, Item{Comp: new(selectComp(*it.Comp, cs))})
				break
			}
		}
	}
	return out
}
