package ical

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Scope says what an edit of a recurring event changes: the series (its
// master) or one occurrence (its override). "This and following" is not
// offered (design §5.6).
type Scope string

// The edit scopes.
const (
	ScopeSeries     Scope = "series"
	ScopeOccurrence Scope = "occurrence"
)

// Fields is an edit: nil leaves a field as it is; a pointer to "" clears a text field.
//
// Text is given unescaped (NewEvent and ApplyEdit escape it). Start and End
// are a zoned time, a UTC instant or an all-day date (Time); a floating
// time is refused, as Proton's write path refuses it. RRule is in Proton's
// set (checkRRule), written in Proton's form (a MONTHLY ordinal BYDAY as
// BYSETPOS, a DAILY BYDAY as WEEKLY). Alarms are minutes before the start
// (negative after it, as an all-day event's "on the day at 09:00", -540).
type Fields struct {
	Summary, Description, Location *string
	Start, End                     *Time
	RRule                          *string // "" removes the recurrence
	Alarms                         *[]int  // minutes before; replaces every relative alarm
	Busy                           *bool   // TRANSP OPAQUE / TRANSPARENT
}

// SeriesHasExceptions refuses a series edit that would leave an EXDATE or
// an override's RECURRENCE-ID at a time the new series no longer produces
// (design §5.6): nothing is dropped silently.
const SeriesHasExceptions RefusalCode = "pcb:series-has-exceptions"

// NewEvent is a new event's object: one VCALENDAR (as ical.Object writes
// it) holding one VEVENT with uid, DTSTAMP now and SEQUENCE:0, and the
// fields. It needs Summary, Start and End. Errors are *Refusal.
func NewEvent(uid string, f Fields, now time.Time) ([]byte, error) {
	if uid == "" || hasControl(uid) {
		return nil, refuse(BadData, "a new event needs a UID without control characters")
	}
	if f.Summary == nil || *f.Summary == "" || f.Start == nil || f.End == nil {
		return nil, refuse(BadData, "a new event needs a summary, a start and an end")
	}
	ev := Component{Name: "VEVENT"}
	ev.add(Property{Name: "UID", Value: uid})
	ev.add(Property{Name: "DTSTAMP", Value: dtstamp(now)})
	ev.add(Property{Name: "SEQUENCE", Value: "0"})
	if r := applyFields(&ev, f, true); r != nil {
		return nil, r
	}
	if r := checkStartOnRule(ev); r != nil {
		return nil, r
	}
	cal := Component{Name: "VCALENDAR"}
	cal.add(Property{Name: "VERSION", Value: "2.0"})
	cal.add(Property{Name: "PRODID", Value: prodID})
	cal.add(Property{Name: "CALSCALE", Value: "GREGORIAN"})
	cal.Items = append(cal.Items, Item{Comp: &ev})
	return cal.Bytes(), nil
}

// ApplyEdit patches a stored object (one VCALENDAR: master and overrides,
// as service.Object.Data holds it) with f, and returns the whole object.
// It never rebuilds the object from its view: every line f does not name
// is kept as it is, other VEVENTs and nested components included.
//
// ScopeSeries edits the master (recurrenceID is ignored: an occurrence's
// id may name its series). A change that moves Start and End by the same
// wall-clock delta in their zone moves every EXDATE and override
// RECURRENCE-ID by that delta, the overrides' own times staying, and the
// kept RRULE's UNTIL with them; a change of End alone moves nothing. A
// Start given without an End moves the End by the same delta (carryEnd),
// so it is such a shift. Any
// other change of a series with exceptions that could leave one off the
// new rule (an RRULE change or removal, a Start and an End moved by
// different deltas, a change of zone or between date and time, a shift that
// puts a moved exception on a day the rule's BYDAY, BYMONTHDAY or BYMONTH
// no longer yields) is refused, a *Refusal SeriesHasExceptions naming how
// many there are. A start its own rule does not yield (BYDAY=MO kept with
// a start moved to a Tuesday) is refused BadData: the rule must change
// with the start; BYDAY is never rewritten.
//
// ScopeOccurrence edits the override at recurrenceID, or makes it from the
// master (its lines without RRULE and EXDATE, alarms included, at that
// occurrence's start and with the series' duration) when the rule yields
// an occurrence starting exactly there (BadData otherwise); an RRULE is
// refused.
//
// Every VEVENT changed gets DTSTAMP now and its SEQUENCE bumped, but for
// an edit of its alarms alone (alarmsOnly): alarms are no revision of the
// event (RFC 5545 §3.8.7.4) and an invitation, whose SEQUENCE is the
// organizer's, takes nothing but them. The input is not modified. Errors
// are *Refusal, except a stored object that does not parse.
func ApplyEdit(vcal []byte, scope Scope, recurrenceID *Time, f Fields, now time.Time) ([]byte, error) {
	if r := checkGivenTimes(f); r != nil {
		return nil, r
	}
	cal, err := parseStored(vcal)
	if err != nil {
		return nil, err
	}
	switch scope {
	case ScopeSeries:
		master := storedMaster(cal)
		if master == nil {
			return nil, refuse(BadData, "the object holds one occurrence and no series: edit the occurrence")
		}
		if stored, ok := master.Get("RRULE"); ok && f.RRule != nil && sameRule(stored.Value, *f.RRule) {
			// The stored rule echoed back (a client sending the whole view):
			// kept as stored, so moveSeries' shifted UNTIL is what is written.
			f.RRule = nil
		}
		f = carryEnd(*master, f)
		moved, r := moveSeries(cal, master, f, now)
		if r != nil {
			return nil, r
		}
		if r := applyFields(master, f, true); r != nil {
			return nil, r
		}
		if r := checkMoved(cal, master, moved); r != nil {
			return nil, r
		}
		if f.Start != nil || f.RRule != nil {
			if r := checkStartOnRule(*master); r != nil {
				return nil, r
			}
		}
		touchEdited(master, now, !alarmsOnly(f))
	case ScopeOccurrence:
		if recurrenceID == nil {
			return nil, refuse(BadData, "an occurrence edit needs the occurrence's RECURRENCE-ID")
		}
		ev, r := overrideAt(cal, *recurrenceID)
		if r != nil {
			return nil, r
		}
		f = carryEnd(*ev, f)
		if r := applyFields(ev, f, false); r != nil {
			return nil, r
		}
		touchEdited(ev, now, !alarmsOnly(f))
	default:
		return nil, refuse(BadData, "an edit scope other than series or occurrence")
	}
	return cal.Bytes(), nil
}

// DeleteOccurrence removes one occurrence of a series: an EXDATE at
// recurrenceID, in the form of the master's DTSTART, and the override at
// that RECURRENCE-ID if there is one. The master gets DTSTAMP now and its
// SEQUENCE bumped. An event that does not recur, an occurrence already
// deleted, a time the rule does not yield (off its days or time, after
// COUNT or UNTIL, before the series) or of another value type than the
// series' start is refused (*Refusal BadData): never a dead EXDATE.
func DeleteOccurrence(vcal []byte, recurrenceID Time, now time.Time) ([]byte, error) {
	cal, err := parseStored(vcal)
	if err != nil {
		return nil, err
	}
	master := storedMaster(cal)
	if master == nil {
		return nil, refuse(BadData, "the object holds one occurrence and no series: delete the object")
	}
	start, r := seriesStart(*master, recurrenceID)
	if r != nil {
		return nil, r
	}
	dropped := false
	kept := cal.Items[:0:0]
	for _, it := range cal.Items {
		if rid, ok := overrideRID(it.Comp); ok && sameOccurrence(rid, recurrenceID) {
			dropped = true
			continue
		}
		kept = append(kept, it)
	}
	cal.Items = kept
	if hasExdate(*master, recurrenceID) {
		if !dropped {
			return nil, refuse(BadData, "the occurrence is already deleted")
		}
	} else {
		params, value := encodeLike(recurrenceID, start)
		at := lastPropIndex(*master, "EXDATE")
		if at < 0 {
			at = lastPropIndex(*master, "RRULE")
		}
		insertProp(master, at+1, Property{Name: "EXDATE", Params: params, Value: value})
	}
	touchEdited(master, now, true)
	return cal.Bytes(), nil
}

// parseStored parses a stored object: one VCALENDAR.
func parseStored(vcal []byte) (*Component, error) {
	comps, err := Parse(vcal)
	if err != nil {
		return nil, err
	}
	if len(comps) != 1 || !strings.EqualFold(comps[0].Name, "VCALENDAR") {
		return nil, errors.New("ical: an event object is one VCALENDAR")
	}
	return &comps[0], nil
}

// storedMaster is the first VEVENT without RECURRENCE-ID, nil if none.
func storedMaster(cal *Component) *Component {
	for _, it := range cal.Items {
		if it.Comp != nil && strings.EqualFold(it.Comp.Name, "VEVENT") {
			if _, ok := it.Comp.Get("RECURRENCE-ID"); !ok {
				return it.Comp
			}
		}
	}
	return nil
}

// storedOverrides are the VEVENTs with a RECURRENCE-ID.
func storedOverrides(cal *Component) []*Component {
	var out []*Component
	for _, it := range cal.Items {
		if _, ok := overrideRID(it.Comp); ok {
			out = append(out, it.Comp)
		}
	}
	return out
}

// overrideRID is c's RECURRENCE-ID when c is a VEVENT with one that decodes.
func overrideRID(c *Component) (Time, bool) {
	if c == nil || !strings.EqualFold(c.Name, "VEVENT") {
		return Time{}, false
	}
	p, ok := c.Get("RECURRENCE-ID")
	if !ok {
		return Time{}, false
	}
	t, err := decodeTime(p, p.Value)
	return t, err == nil
}

// sameOccurrence: the same date, or the same instant (a floating time: the same
// wall clock).
func sameOccurrence(a, b Time) bool {
	if (a.Date != "") != (b.Date != "") {
		return false
	}
	if a.Date != "" {
		return a.Date == b.Date
	}
	return a.At.Equal(b.At)
}

// startsBefore: a is strictly before b, both dates or both times.
func startsBefore(a, b Time) bool {
	if a.Date != "" {
		return a.Date < b.Date
	}
	return a.At.Before(b.At)
}

// hasExdate: an EXDATE of ev names t.
func hasExdate(ev Component, t Time) bool {
	for _, p := range ev.Props() {
		if !strings.EqualFold(p.Name, "EXDATE") {
			continue
		}
		for v := range strings.SplitSeq(p.Value, ",") {
			if x, err := decodeTime(p, v); err == nil && sameOccurrence(x, t) {
				return true
			}
		}
	}
	return false
}

// seriesStart is the DTSTART of a recurring master, after checking that
// rid can name one of its occurrences: the master recurs, rid is of its
// start's value type and not before it.
func seriesStart(master Component, rid Time) (Time, *Refusal) {
	if _, ok := master.Get("RRULE"); !ok {
		return Time{}, refuse(BadData, "the event does not recur")
	}
	p, ok := master.Get("DTSTART")
	if !ok {
		return Time{}, refuse(BadData, "the stored series has no DTSTART")
	}
	start, err := decodeTime(p, p.Value)
	if err != nil {
		return Time{}, refuse(BadData, "the stored series' DTSTART is malformed")
	}
	if (start.Date != "") != (rid.Date != "") {
		return Time{}, refuse(BadData, "a RECURRENCE-ID of another value type than the series' start")
	}
	if startsBefore(rid, start) {
		return Time{}, refuse(BadData, "a RECURRENCE-ID before the series' start")
	}
	on, r := onRule(master, rid)
	if r != nil {
		return Time{}, r
	}
	if !on {
		return Time{}, refuse(BadData, "no occurrence of the series starts at this RECURRENCE-ID")
	}
	return start, nil
}

// onRule: the master's rule yields an occurrence starting at t (DTSTART
// counts, RFC 5545 §3.8.5.3), whatever its EXDATEs and overrides: Expand
// over the second at t, the EXDATEs removed and no override given.
func onRule(master Component, t Time) (bool, *Refusal) {
	probe := master.Clone()
	probe.removeProps(func(p Property) bool { return strings.EqualFold(p.Name, "EXDATE") })
	from := t.At
	if t.Date != "" {
		from, _ = time.Parse(time.DateOnly, t.Date)
	}
	occ, _, err := Expand(probe, nil, from, from.Add(time.Second), time.UTC, 1000)
	if err != nil {
		var r *Refusal
		if errors.As(err, &r) {
			return false, r
		}
		return false, refuse(BadData, "the stored series cannot be expanded")
	}
	return slices.ContainsFunc(occ, func(o Occurrence) bool {
		if t.Date != "" {
			return o.AllDay && o.StartDate == t.Date
		}
		return !o.AllDay && o.Start.Equal(t.At)
	}), nil
}

// startOnRule: the master's DTSTART is one its RRULE yields (true for an
// event that does not recur). RFC 5545 counts a DTSTART off the rule as the
// first occurrence, but every later one follows the rule: a start moved to
// a Tuesday under BYDAY=MO would recur on Mondays.
func startOnRule(master Component) (bool, *Refusal) {
	p, ok := master.Get("RRULE")
	if !ok {
		return true, nil
	}
	tm, r := readTiming(master, time.UTC)
	if r != nil {
		return false, r
	}
	ru, r := parseRule(p.Value, tm.start)
	if r != nil {
		return false, r
	}
	_, dates, _ := ru.period(tm.start.wall, 0, nil)
	return slices.ContainsFunc(dates, tm.start.wall.Equal), nil
}

// checkStartOnRule refuses a series whose DTSTART its own rule does not
// yield.
func checkStartOnRule(master Component) *Refusal {
	on, r := startOnRule(master)
	switch {
	case r != nil:
		return r
	case !on:
		return refuse(BadData, "the start is not a day the RRULE yields: change the RRULE with the start")
	}
	return nil
}

// overrideAt is the override at rid: the stored one, or a new one made
// from the master and added after the last VEVENT.
func overrideAt(cal *Component, rid Time) (*Component, *Refusal) {
	for _, ov := range storedOverrides(cal) {
		if t, _ := overrideRID(ov); sameOccurrence(t, rid) {
			return ov, nil
		}
	}
	master := storedMaster(cal)
	if master == nil {
		return nil, refuse(BadData, "no occurrence at this RECURRENCE-ID")
	}
	start, r := seriesStart(*master, rid)
	if r != nil {
		return nil, r
	}
	if hasExdate(*master, rid) {
		return nil, refuse(BadData, "the occurrence is deleted (EXDATE)")
	}
	d, err := decodeVEvent(*master)
	if err != nil {
		return nil, refuse(BadData, "the stored series is malformed")
	}
	ov := master.Clone()
	ov.removeProps(func(p Property) bool {
		switch strings.ToUpper(p.Name) {
		case "RRULE", "EXDATE", "RDATE", "EXRULE":
			return true
		}
		return false
	})
	params, value := encodeLike(rid, start)
	replaceProp(&ov, Property{Name: "DTSTART", Params: params, Value: value}, "DTSTART")
	insertProp(&ov, indexOf(ov, "UID")+1, Property{Name: "RECURRENCE-ID", Params: params, Value: value})
	if p, ok := ov.Get("DTEND"); ok {
		end := Time{At: rid.At.Add(d.End.At.Sub(d.Start.At))}
		if rid.Date != "" {
			from, _ := time.Parse(time.DateOnly, d.Start.Date)
			to, _ := time.Parse(time.DateOnly, d.End.Date)
			at, _ := time.Parse(time.DateOnly, rid.Date)
			end = Time{Date: at.Add(to.Sub(from)).Format(time.DateOnly)}
		}
		form, err := decodeTime(p, p.Value)
		if err != nil {
			return nil, refuse(BadData, "the stored series' DTEND is malformed")
		}
		params, value := encodeLike(end, form)
		replaceProp(&ov, Property{Name: "DTEND", Params: params, Value: value}, "DTEND")
	}
	at := len(cal.Items)
	for i, it := range cal.Items {
		if it.Comp != nil && strings.EqualFold(it.Comp.Name, "VEVENT") {
			at = i + 1
		}
	}
	cal.Items = slices.Insert(cal.Items, at, Item{Comp: &ov})
	return &ov, nil
}

// OccurrenceAt is the VEVENT of master's occurrence at rid, as a new
// changed date of the series that changes nothing yet: master's content at
// that RECURRENCE-ID (Unix seconds, midnight UTC for a DATE, as
// Incoming.Exceptions keys them). ok is false when master has no
// occurrence there: it does not recur, or its rule or an EXDATE says so.
func OccurrenceAt(master Component, rid int64) (Component, bool) {
	cal := Component{Name: "VCALENDAR", Items: []Item{{Comp: new(master.Clone())}}}
	ov, r := overrideAt(&cal, ridOf(master, rid))
	if r != nil {
		return Component{}, false
	}
	return *ov, true
}

// Excludes reports whether an EXDATE of master names rid (as
// OccurrenceAt's).
func Excludes(master Component, rid int64) bool { return hasExdate(master, ridOf(master, rid)) }

// RecurrenceID is c's RECURRENCE-ID as Incoming.Exceptions keys it (Unix
// seconds, midnight UTC for a DATE); ok is false when it has none, or none
// that can be read.
func RecurrenceID(c Component) (rid int64, ok bool) {
	t, ok := overrideRID(&c)
	return ridAt(t), ok
}

// Exdates are the occurrences c's EXDATEs name, as RecurrenceID gives them,
// each once, in order. A value that cannot be read is left out.
func Exdates(c Component) []int64 {
	var out []int64
	for _, p := range c.Props() {
		if !strings.EqualFold(p.Name, "EXDATE") {
			continue
		}
		for v := range strings.SplitSeq(p.Value, ",") {
			if t, err := decodeTime(p, v); err == nil {
				out = append(out, ridAt(t))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// TimedExdates is c with each EXDATE that names a day (VALUE=DATE) naming that
// day's occurrence instead, when c starts at a time: at the clock and in the zone
// of its DTSTART, as Expand reads it. Exdates, Excludes and OccurrenceAt then
// know it. Without such an EXDATE it is c itself.
func TimedExdates(c Component) Component {
	start, ok := c.Get("DTSTART")
	if !ok || len(start.Value) < len(localLayout) {
		return c
	}
	clock := start.Value[len(dateLayout):] // "T100000", or with its Z
	days := func(p Property) bool {
		v, _ := param(p.Params, "VALUE")
		return strings.EqualFold(p.Name, "EXDATE") && strings.EqualFold(v, "DATE")
	}
	if !slices.ContainsFunc(c.Props(), days) {
		return c
	}
	out := c.Clone()
	for i, it := range out.Items {
		if it.Comp != nil || !days(it.Prop) {
			continue
		}
		var at []string
		for v := range strings.SplitSeq(it.Prop.Value, ",") {
			at = append(at, v+clock)
		}
		out.Items[i].Prop = Property{Name: it.Prop.Name, Params: start.Params, Value: strings.Join(at, ",")}
	}
	return out
}

// WithoutExdates is c without its EXDATEs: the rule alone.
func WithoutExdates(c Component) Component {
	out := c.Clone()
	out.removeProps(func(p Property) bool { return strings.EqualFold(p.Name, "EXDATE") })
	return out
}

// ridAt is ridOf's inverse.
func ridAt(t Time) int64 {
	if t.Date != "" {
		day, _ := time.Parse(time.DateOnly, t.Date)
		return day.Unix()
	}
	return t.At.Unix()
}

// ridOf is rid in the value type of master's DTSTART: a date or an
// instant.
func ridOf(master Component, rid int64) Time {
	at := time.Unix(rid, 0).UTC()
	if p, ok := master.Get("DTSTART"); ok {
		if start, err := decodeTime(p, p.Value); err == nil && start.Date != "" {
			return Time{Date: at.Format(time.DateOnly)}
		}
	}
	return Time{At: at}
}

// exceptionCount is how many EXDATE values and overrides the series has.
func exceptionCount(cal *Component, master *Component) int {
	n := len(storedOverrides(cal))
	for _, p := range master.Props() {
		if strings.EqualFold(p.Name, "EXDATE") {
			n += strings.Count(p.Value, ",") + 1
		}
	}
	return n
}

func seriesHasExceptions(n int) *Refusal {
	return refuse(SeriesHasExceptions, fmt.Sprintf(
		"the series has %d exceptions (deleted or changed occurrences) this change would leave off its occurrences: edit them first, or change only its times by one shift that keeps them on its rule", n))
}

// moveSeries applies design §5.6's rule for a series edit, before f is
// applied to the master. A change that cannot orphan an exception (none,
// End alone, the same rule) moves nothing. A shift of Start (and End, by
// the same wall-clock delta) moves the RRULE's UNTIL when the rule is kept,
// and every EXDATE and override RECURRENCE-ID; it returns those moved
// values, which checkMoved then holds against the new master. Anything
// else that could orphan an exception is refused.
func moveSeries(cal *Component, master *Component, f Fields, now time.Time) ([]Time, *Refusal) {
	n := exceptionCount(cal, master)
	stored, hasRule := master.Get("RRULE")
	keepsRule := f.RRule == nil || hasRule && sameRule(stored.Value, *f.RRule)
	if n > 0 && !keepsRule {
		return nil, seriesHasExceptions(n)
	}
	if f.Start == nil {
		return nil, nil // occurrences start where they did
	}
	d, err := decodeVEvent(*master)
	if err != nil {
		return nil, refuse(BadData, "the stored series is malformed")
	}
	if !sameForm(d.Start, *f.Start) {
		if n > 0 {
			return nil, seriesHasExceptions(n)
		}
		return nil, nil
	}
	delta := shiftOf(d.Start, *f.Start)
	if delta == 0 {
		return nil, nil
	}
	if n > 0 {
		_, hasDTEnd := master.Get("DTEND")
		switch {
		case f.End == nil && hasDTEnd: // the start moves alone
			return nil, seriesHasExceptions(n)
		case f.End != nil && (!sameForm(d.End, *f.End) || shiftOf(d.End, *f.End) != delta):
			return nil, seriesHasExceptions(n)
		}
	}
	if hasRule && keepsRule {
		if r := shiftUntil(master, d.Start, *f.Start, delta); r != nil {
			return nil, r
		}
	}
	var moved []Time
	shift := func(p Property, v string) (string, bool) {
		t, err := decodeTime(p, v)
		if err != nil {
			return "", false
		}
		to, ok := shiftException(t, d.Start, delta)
		if !ok {
			return "", false
		}
		moved = append(moved, to)
		_, value := encodeLike(to, t)
		return value, true
	}
	for i, it := range master.Items {
		if it.Comp != nil || !strings.EqualFold(it.Prop.Name, "EXDATE") {
			continue
		}
		values := strings.Split(it.Prop.Value, ",")
		for j, v := range values {
			var ok bool
			if values[j], ok = shift(it.Prop, v); !ok {
				return nil, seriesHasExceptions(n)
			}
		}
		master.Items[i].Prop.Value = strings.Join(values, ",")
	}
	for _, ov := range storedOverrides(cal) {
		i := indexOf(*ov, "RECURRENCE-ID")
		v, ok := shift(ov.Items[i].Prop, ov.Items[i].Prop.Value)
		if !ok {
			return nil, seriesHasExceptions(n)
		}
		ov.Items[i].Prop.Value = v
		touchEdited(ov, now, true)
	}
	return moved, nil
}

// checkMoved refuses a shift that left a moved exception off the new
// master's rule (a weekday or day of the month its BYDAY, BYMONTHDAY,
// BYMONTH or BYSETPOS no longer yields, or past its end): the EXDATE would
// delete nothing, the override would replace nothing.
func checkMoved(cal *Component, master *Component, moved []Time) *Refusal {
	for _, t := range moved {
		on, r := onRule(*master, t)
		if r != nil {
			return r
		}
		if !on {
			return seriesHasExceptions(exceptionCount(cal, master))
		}
	}
	return nil
}

// shiftUntil moves the master's RRULE UNTIL with its start, so the series
// keeps its last occurrence: a UTC or local UNTIL by the wall-clock delta
// (on the start's wall clock), a DATE UNTIL by the days the start's date
// moved. The other parts keep their bytes.
func shiftUntil(master *Component, from, to Time, delta time.Duration) *Refusal {
	i := indexOf(*master, "RRULE")
	parts := strings.Split(master.Items[i].Prop.Value, ";")
	for j, kv := range parts {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.EqualFold(k, "UNTIL") {
			continue
		}
		utc := len(v) == 16 && v[15] == 'Z'
		switch {
		case len(v) == 8:
			day, err := time.Parse(dateLayout, v)
			if err != nil {
				return refuse(BadData, "the stored RRULE UNTIL is malformed")
			}
			days := shiftOf(Time{Date: wallDate(from)}, Time{Date: wallDate(to)})
			v = day.Add(days).Format(dateLayout)
		case len(v) == 15 || utc:
			w, err := time.Parse(localLayout, v[:15])
			if err != nil {
				return refuse(BadData, "the stored RRULE UNTIL is malformed")
			}
			if !utc {
				v = w.Add(delta).Format(localLayout)
				break
			}
			moved, _ := shiftException(Time{At: w}, Time{TZID: from.TZID}, delta)
			v = moved.At.UTC().Format(localLayout) + "Z"
		default:
			return refuse(BadData, "the stored RRULE UNTIL is malformed")
		}
		parts[j] = k + "=" + v
	}
	master.Items[i].Prop.Value = strings.Join(parts, ";")
	return nil
}

// wallDate is t's date (YYYY-MM-DD) on its own wall clock.
func wallDate(t Time) string {
	if t.Date != "" {
		return t.Date
	}
	return wallAsUTC(t.At, wallZone(t)).Format(time.DateOnly)
}

// sameForm: both dates, or both times in the same zone (or both UTC).
func sameForm(a, b Time) bool {
	return (a.Date != "") == (b.Date != "") && a.TZID == b.TZID && a.Floating == b.Floating
}

// wallAsUTC is t's wall clock in loc, as if it were UTC: deltas between them
// are wall-clock deltas, the same across a DST change.
func wallAsUTC(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// wallZone is t's zone for wall clocks: its TZID's, else UTC (a floating
// time's At already holds its wall clock as UTC).
func wallZone(t Time) *time.Location {
	if loc, _, ok := location(t.TZID); ok {
		return loc
	}
	return time.UTC
}

// shiftOf is b - a on the wall clock of their (same) form.
func shiftOf(a, b Time) time.Duration {
	if a.Date != "" {
		x, _ := time.Parse(time.DateOnly, a.Date)
		y, _ := time.Parse(time.DateOnly, b.Date)
		return y.Sub(x)
	}
	loc := wallZone(a)
	return wallAsUTC(b.At, loc).Sub(wallAsUTC(a.At, loc))
}

// shiftException moves t, an exception of the series starting at start, by
// delta on the series' wall clock: the occurrence it names moves as the
// series' occurrences do (a wall clock in a DST overlap or gap resolved as
// Expand does). false when t is not of start's value type.
func shiftException(t, start Time, delta time.Duration) (Time, bool) {
	if (t.Date != "") != (start.Date != "") || t.Floating != start.Floating {
		return Time{}, false
	}
	if t.Date != "" {
		d, err := time.Parse(time.DateOnly, t.Date)
		if err != nil {
			return Time{}, false
		}
		return Time{Date: d.Add(delta).Format(time.DateOnly)}, true
	}
	loc := wallZone(start)
	w := wallAsUTC(t.At, loc).Add(delta)
	t.At = resolve(w, loc)
	return t, true
}

// encodeLike writes t in form's form: a DATE, a wall clock of form's zone,
// a floating wall clock, or UTC.
func encodeLike(t, form Time) (params, value string) {
	switch {
	case form.Date != "":
		return ";VALUE=DATE", strings.ReplaceAll(t.Date, "-", "")
	case form.Floating:
		return "", t.At.Format(localLayout)
	case form.TZID != "":
		return ";TZID=" + form.TZID, t.At.In(wallZone(form)).Format(localLayout)
	}
	return "", t.At.UTC().Format(localLayout) + "Z"
}

// timeProp is the property name set to t, refused when Proton could not
// store it: a floating time, an unknown zone, a malformed date, no instant.
func timeProp(name string, t Time) (Property, *Refusal) {
	switch {
	case t.Date != "":
		if d, err := time.Parse(time.DateOnly, t.Date); err != nil || d.Format(time.DateOnly) != t.Date {
			return Property{}, refuse(BadData, name+" is not a date YYYY-MM-DD")
		}
	case t.Floating:
		return Property{}, refuse(Floating, name+" is a floating time: give a zone or an offset")
	case t.At.IsZero():
		return Property{}, refuse(BadData, name+" has neither a date nor an instant")
	case t.TZID != "":
		if _, _, ok := location(t.TZID); !ok {
			return Property{}, refuse(UnknownTZID, name+" has a time zone that is not known")
		}
	}
	params, value := encodeLike(t, t)
	return Property{Name: name, Params: params, Value: value}, nil
}

// carryEnd is f with its End filled in when only a Start is given and ev
// has a DTEND: the end moves by the same delta, so the event keeps its
// length (a move is not a change of length). On the same wall clock (the
// start's zone, or both dates) the delta is a wall-clock one, as moveSeries'
// shift is; moved to another form or zone the length elapses the same. An
// event with a DURATION already keeps it, and an End given wins: both are
// left as they are.
func carryEnd(ev Component, f Fields) Fields {
	if f.Start == nil || f.End != nil {
		return f
	}
	sp, ok := ev.Get("DTSTART")
	ep, hasEnd := ev.Get("DTEND")
	if !ok || !hasEnd {
		return f
	}
	start, err1 := decodeTime(sp, sp.Value)
	end, err2 := decodeTime(ep, ep.Value)
	if err1 != nil || err2 != nil || (start.Date != "") != (end.Date != "") || (start.Date != "") != (f.Start.Date != "") || start.Floating || end.Floating || f.Start.Floating {
		return f
	}
	switch {
	case sameForm(start, *f.Start):
		if moved, ok := shiftException(end, end, shiftOf(start, *f.Start)); ok {
			f.End = &moved
		}
	case start.Date == "":
		f.End = &Time{At: f.Start.At.Add(end.At.Sub(start.At)), TZID: f.Start.TZID}
	}
	return f
}

// checkGivenTimes refuses a Start or End timeProp refuses, before any
// other rule looks at them.
func checkGivenTimes(f Fields) *Refusal {
	if f.Start != nil {
		if _, r := timeProp("DTSTART", *f.Start); r != nil {
			return r
		}
	}
	if f.End != nil {
		if _, r := timeProp("DTEND", *f.End); r != nil {
			return r
		}
	}
	return nil
}

// applyFields writes f into ev. rruleOK is false for an override.
func applyFields(ev *Component, f Fields, rruleOK bool) *Refusal {
	if f.Start != nil {
		p, r := timeProp("DTSTART", *f.Start)
		if r != nil {
			return r
		}
		replaceProp(ev, p, "DTSTART")
	}
	if f.End != nil {
		p, r := timeProp("DTEND", *f.End)
		if r != nil {
			return r
		}
		replaceProp(ev, p, "DTEND", "DURATION")
	}
	if f.Start != nil || f.End != nil {
		if r := checkSpan(*ev); r != nil {
			return r
		}
	}
	if f.RRule != nil {
		if !rruleOK {
			return refuse(UnsupportedRecurrence, "an occurrence takes no RRULE")
		}
		stored, has := ev.Get("RRULE")
		switch {
		case *f.RRule == "":
			ev.removeProps(func(p Property) bool { return strings.EqualFold(p.Name, "RRULE") })
		case has && sameRule(stored.Value, *f.RRule): // kept as written
		default:
			rule, r := protonRule(*ev, *f.RRule)
			if r != nil {
				return r
			}
			replaceProp(ev, Property{Name: "RRULE", Value: rule}, "RRULE")
		}
	}
	for _, t := range []struct {
		name string
		v    *string
	}{{"SUMMARY", f.Summary}, {"DESCRIPTION", f.Description}, {"LOCATION", f.Location}} {
		switch {
		case t.v == nil:
		case *t.v == "":
			ev.removeProps(func(p Property) bool { return strings.EqualFold(p.Name, t.name) })
		default:
			v := escapeText(*t.v)
			if hasControl(v) {
				return refuse(BadData, t.name+" holds a control character")
			}
			replaceProp(ev, Property{Name: t.name, Value: v}, t.name)
		}
	}
	if f.Busy != nil {
		transp := "OPAQUE"
		if !*f.Busy {
			transp = "TRANSPARENT"
		}
		replaceProp(ev, Property{Name: "TRANSP", Value: transp}, "TRANSP")
	}
	if f.Alarms != nil {
		return replaceAlarms(ev, *f.Alarms)
	}
	return nil
}

// checkSpan refuses a DTSTART and DTEND that are not both dates or both
// times, or an end before the start.
func checkSpan(ev Component) *Refusal {
	sp, _ := ev.Get("DTSTART")
	start, err := decodeTime(sp, sp.Value)
	if err != nil {
		return refuse(BadData, "the stored DTSTART is malformed")
	}
	ep, ok := ev.Get("DTEND")
	if !ok {
		return nil
	}
	end, err := decodeTime(ep, ep.Value)
	switch {
	case err != nil:
		return refuse(BadData, "the stored DTEND is malformed")
	case (start.Date != "") != (end.Date != ""):
		return refuse(BadData, "the start and the end are not both dates or both times")
	case startsBefore(end, start):
		return refuse(BadData, "the end is before the start")
	}
	return nil
}

// protonRule is rule in Proton's form, refused outside Proton's set
// (checkRRule against ev's DTSTART).
func protonRule(ev Component, rule string) (string, *Refusal) {
	if hasControl(rule) {
		return "", refuse(BadData, "RRULE holds a control character")
	}
	rule = normalRule(rule)
	sp, _ := ev.Get("DTSTART")
	start, r := parseWhen(&sp, sp.Value, nil)
	if r != nil {
		return "", r
	}
	if r := checkRRule(rule, start); r != nil {
		return "", r
	}
	return rule, nil
}

// normalRule is rule without an "RRULE:" prefix, in Proton's form.
func normalRule(rule string) string {
	rule = strings.TrimSpace(rule)
	if len(rule) >= 6 && strings.EqualFold(rule[:6], "RRULE:") {
		rule = rule[6:]
	}
	if v, ok := monthlyOrdinal(rule); ok {
		rule = v
	}
	if v, ok := dailyByday(rule); ok {
		rule = v
	}
	return rule
}

// sameRule compares two RRULEs by meaning as IsSharedSignedChange does:
// parts in any order, case-folded, INTERVAL=1 as absent.
func sameRule(a, b string) bool {
	key := func(r string) string {
		if r = normalRule(r); r == "" {
			return ""
		}
		parts := slices.DeleteFunc(strings.Split(strings.ToUpper(r), ";"), func(s string) bool { return s == "INTERVAL=1" })
		slices.Sort(parts)
		return strings.Join(parts, ";")
	}
	return key(a) == key(b)
}

// RuleEnd is how an RRULE ends, as written: its COUNT and UNTIL values,
// both "" for an endless rule.
type RuleEnd struct{ Count, Until string }

// Endless is true for a rule with neither COUNT nor UNTIL.
func (e RuleEnd) Endless() bool { return e.Count == "" && e.Until == "" }

// EndOfRule reads rule's end (an "RRULE:" prefix allowed); a rule
// rruleParts refuses is that *Refusal.
func EndOfRule(rule string) (RuleEnd, error) {
	parts, _, r := rruleParts(normalRule(rule))
	if r != nil {
		return RuleEnd{}, r
	}
	return RuleEnd{Count: parts["COUNT"], Until: parts["UNTIL"]}, nil
}

// replaceAlarms replaces every VALARM the view shows as an Alarm (a whole
// number of minutes relative to the start) by one alarm per entry: an
// existing one at those minutes is kept as it is (its ACTION, an e-mail
// notification included, and its other lines; each used once), a new
// minute value gets a DISPLAY alarm in the wording ical.Alarms renders.
// Other VALARMs stay. Alarms Proton would drop (NotificationsFromAlarms:
// more than ten, after a timed event's start, a day or more after an
// all-day one's) are refused; an e-mail alarm kept is left out of that
// check: e-mail notifications are Proton-side (Notification), so a write
// drops it from the device list and the row keeps its own.
func replaceAlarms(ev *Component, minutes []int) *Refusal {
	sp, _ := ev.Get("DTSTART")
	allDay := strings.EqualFold(firstParam(sp, "VALUE"), "DATE")
	text := "Reminder"
	if allDay {
		text = "Reminder (all-day event)"
	}
	var stored []*Component // the relative alarms, unused yet
	for _, it := range ev.Items {
		if it.Comp != nil {
			if _, relative := alarmOf(*it.Comp); relative {
				stored = append(stored, it.Comp)
			}
		}
	}
	alarms := make([]Component, len(minutes))
	for i, m := range minutes {
		if j := slices.IndexFunc(stored, func(c *Component) bool {
			a, _ := alarmOf(*c)
			return a.MinutesBefore == m
		}); j >= 0 {
			alarms[i] = stored[j].Clone()
			stored = slices.Delete(stored, j, j+1)
			continue
		}
		trigger := fmt.Sprintf("-PT%dM", m)
		if m <= 0 {
			trigger = fmt.Sprintf("PT%dM", -m)
		}
		a := Component{Name: "VALARM"}
		a.add(Property{Name: "ACTION", Value: "DISPLAY"})
		a.add(Property{Name: "TRIGGER", Value: trigger})
		a.add(Property{Name: "DESCRIPTION", Value: text})
		alarms[i] = a
	}
	device := slices.DeleteFunc(slices.Clone(alarms), func(c Component) bool {
		a, _ := alarmOf(c)
		return strings.TrimSpace(a.Action) == "EMAIL"
	})
	if _, dropped := NotificationsFromAlarms(device, allDay); dropped > 0 {
		return refuse(BadData, fmt.Sprintf("an alarm Proton cannot keep: at most %d, none after a timed event's start or a day after an all-day one's", MaxNotifications))
	}
	kept := ev.Items[:0:0]
	for _, it := range ev.Items {
		if it.Comp != nil {
			if _, relative := alarmOf(*it.Comp); relative {
				continue
			}
		}
		kept = append(kept, it)
	}
	ev.Items = kept
	for i := range alarms {
		ev.Items = append(ev.Items, Item{Comp: &alarms[i]})
	}
	return nil
}

func firstParam(p Property, name string) string {
	v, _ := param(p.Params, name)
	return v
}

// textEscaper escapes a TEXT value (RFC 5545 §3.3.11); a CR, LF or CRLF
// is one "\n".
var textEscaper = strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\r", `\n`, "\n", `\n`)

func escapeText(s string) string { return textEscaper.Replace(s) }

// alarmsOnly reports whether f changes the alarms and nothing else.
func alarmsOnly(f Fields) bool {
	return f.Alarms != nil && f.Summary == nil && f.Description == nil && f.Location == nil &&
		f.Start == nil && f.End == nil && f.RRule == nil && f.Busy == nil
}

// touchEdited sets ev's DTSTAMP to now and, when bump, bumps its SEQUENCE
// (absent or not a number counts as 0).
func touchEdited(ev *Component, now time.Time, bump bool) {
	replaceProp(ev, Property{Name: "DTSTAMP", Value: dtstamp(now)}, "DTSTAMP")
	if !bump {
		return
	}
	seq := 0
	if p, ok := ev.Get("SEQUENCE"); ok && isCount(strings.TrimSpace(p.Value)) {
		seq = atoi(strings.TrimSpace(p.Value))
	}
	replaceProp(ev, Property{Name: "SEQUENCE", Value: fmt.Sprint(seq + 1)}, "SEQUENCE")
}

func dtstamp(now time.Time) string { return now.UTC().Format(localLayout) + "Z" }

// replaceProp puts p in place of the first property called one of names
// and removes the others so called; with none, p goes after the last
// property.
func replaceProp(ev *Component, p Property, names ...string) {
	match := func(it Item) bool {
		return it.Comp == nil && slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(it.Prop.Name, n) })
	}
	at := slices.IndexFunc(ev.Items, match)
	if at < 0 {
		ev.addProp(p)
		return
	}
	ev.Items[at] = Item{Prop: p}
	ev.Items = slices.Concat(ev.Items[:at+1], slices.DeleteFunc(slices.Clone(ev.Items[at+1:]), match))
}

// insertProp inserts p at index at of ev's items, kept before the first
// nested component.
func insertProp(ev *Component, at int, p Property) {
	at = min(at, ev.firstSub())
	ev.Items = slices.Insert(ev.Items, at, Item{Prop: p})
}

// lastPropIndex is the index of the last property called name, or -1.
func lastPropIndex(ev Component, name string) int {
	for i := len(ev.Items) - 1; i >= 0; i-- {
		if it := ev.Items[i]; it.Comp == nil && strings.EqualFold(it.Prop.Name, name) {
			return i
		}
	}
	return -1
}
