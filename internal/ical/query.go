package ical

import (
	"slices"
	"strings"
	"time"
)

// CalDAV's search of RFC 4791 over a rendered object: what a calendar-query
// filter (§9.7) means for iCalendar, time ranges by §9.9's tables. The
// CalDAV adapter parses and validates the request; Match evaluates it.
//
// What pcb cannot evaluate on an object (it does not parse, a time it cannot
// place, a recurrence outside Proton's set, a component pcb never stores)
// passes the test: a filter is a conjunction of tests, is-not-defined
// included, so an undecided test only ever adds objects. A client filters
// what it gets; it cannot see what a query lost.

// TimeRange is [Start, End); a zero Start is -infinity, a zero End
// +infinity (RFC 4791 §9.9).
type TimeRange struct{ Start, End time.Time }

// Far bounds of an open range: Expand walks a rule up to maxYear.
var (
	farPast   = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	farFuture = time.Date(maxYear, 12, 31, 0, 0, 0, 0, time.UTC)
)

func (r TimeRange) bounds() (from, to time.Time) {
	from, to = r.Start, r.End
	if from.IsZero() {
		from = farPast
	}
	if to.IsZero() {
		to = farFuture
	}
	return from, to
}

// CompFilter is a comp-filter (§9.7.1): the component Name (any case) is
// absent (NotDefined), or one of them is in Range (nil: any) and matches
// every Props and Comps filter.
type CompFilter struct {
	Name       string
	NotDefined bool
	Range      *TimeRange
	Props      []PropFilter
	Comps      []CompFilter
}

// PropFilter is a prop-filter (§9.7.2): the property Name is absent
// (NotDefined), or one of its occurrences has a value in Range (a DATE or
// DATE-TIME property) and matching Text, and parameters matching Params.
type PropFilter struct {
	Name       string
	NotDefined bool
	Range      *TimeRange
	Text       *TextMatch
	Params     []ParamFilter
}

// ParamFilter is a param-filter (§9.7.3) on the property being tested.
type ParamFilter struct {
	Name       string
	NotDefined bool
	Text       *TextMatch
}

// TextMatch is a text-match (§9.7.5): a substring match, by the i;octet
// collation when Octet, else i;ascii-casemap; Negate inverts it.
type TextMatch struct {
	Text   string
	Octet  bool
	Negate bool
}

// Match reports whether the object data (a VCALENDAR) matches f, the
// filter's top comp-filter, floating and all-day times read in loc.
func Match(data []byte, f CompFilter, loc *time.Location) bool {
	top, err := Parse(data)
	if err != nil || len(top) != 1 {
		return true
	}
	if loc == nil {
		loc = time.UTC
	}
	return matcher{loc: loc}.comps([]Component{top[0]}, f, nil)
}

type matcher struct{ loc *time.Location }

// comps: f against the components cands named f.Name, the children of the
// components of path (outermost first).
func (m matcher) comps(cands []Component, f CompFilter, path []Component) bool {
	var named []Component
	for _, c := range cands {
		if strings.EqualFold(c.Name, f.Name) {
			named = append(named, c)
		}
	}
	if f.NotDefined {
		return len(named) == 0
	}
	for _, c := range named {
		if m.comp(c, f, path) {
			return true
		}
	}
	return false
}

func (m matcher) comp(c Component, f CompFilter, path []Component) bool {
	if f.Range != nil && !m.inRange(c, *f.Range, path) {
		return false
	}
	for _, pf := range f.Props {
		if !m.prop(c, pf, path) {
			return false
		}
	}
	inner := slices.Concat(path, []Component{c})
	for _, cf := range f.Comps {
		if !m.comps(subComponents(c), cf, inner) {
			return false
		}
	}
	return true
}

func subComponents(c Component) []Component {
	var out []Component
	for _, it := range c.Items {
		if it.Comp != nil {
			out = append(out, *it.Comp)
		}
	}
	return out
}

// inRange tests a component's time range: a VEVENT's instances, a VEVENT's
// VALARM's triggers; any other component pcb never stores.
func (m matcher) inRange(c Component, r TimeRange, path []Component) bool {
	n := len(path)
	switch {
	case strings.EqualFold(c.Name, "VEVENT") && n > 0:
		occ, _, ok := m.instances(path[n-1], c, r, 1)
		return !ok || len(occ) > 0
	case strings.EqualFold(c.Name, "VALARM") && n > 1 && strings.EqualFold(path[n-1].Name, "VEVENT"):
		return m.alarmInRange(path[n-2], path[n-1], c, r)
	}
	return true
}

// instances lists the occurrences of ev, one VEVENT of cal, that overlap r
// (§9.9): a master's that no override replaces, an override's own; at most
// max, truncated when cut. ok is false when ev cannot be expanded.
func (m matcher) instances(cal, ev Component, r TimeRange, max int) (occ []Occurrence, truncated, ok bool) {
	from, to := r.bounds()
	if _, override := ev.Get("RECURRENCE-ID"); override {
		occ, truncated, err := Expand(Component{}, []Component{ev}, from, to, m.loc, max)
		return occ, truncated, err == nil
	}
	var overrides []Component
	for _, e := range cal.Subs("VEVENT") {
		if _, ok := e.Get("RECURRENCE-ID"); ok {
			overrides = append(overrides, e)
		}
	}
	all, truncated, err := Expand(ev, overrides, from, to, m.loc, max+len(overrides))
	if err != nil {
		return nil, false, false
	}
	for _, o := range all {
		if !o.Override {
			occ = append(occ, o)
		}
	}
	if len(occ) > max {
		return occ[:max], true, true
	}
	return occ, truncated, true
}

// maxTestInstances bounds the instances one test reads (a VALARM's
// triggers, a DTSTART's or DTEND's values); past it, the test passes
// (cannot decide).
const maxTestInstances = 1000

// alarmInRange: one trigger of alarm, a VALARM of ev, at one of ev's
// instances is in r (§9.9: start <= trigger < end), repetitions included.
func (m matcher) alarmInRange(cal, ev, alarm Component, r TimeRange) bool {
	from, to := r.bounds()
	hit := func(t time.Time) bool { return !t.Before(from) && t.Before(to) }
	trig, ok := alarm.Get("TRIGGER")
	if !ok {
		return true
	}
	repeats, every, ok := alarmRepeats(alarm)
	if !ok {
		return true
	}
	if v, _ := param(trig.Params, "VALUE"); strings.EqualFold(v, "DATE-TIME") {
		at, r := parseStamp(trig, trig.Value, m.loc)
		if r != nil {
			return true
		}
		return anyRepeat(at.instant(), repeats, every, hit)
	}
	offset, ok := parseDuration(trig.Value)
	reach := abs(offset.signed()) + int64(repeats)*int64(every/time.Second)
	if !ok || reach > maxExact {
		return true // an offset or repetition too large to place
	}
	related, _ := param(trig.Params, "RELATED")
	fromEnd := strings.EqualFold(related, "END")
	// The instances whose base (start, or end) can put a trigger in r: a
	// margin of the offset, the repetitions and two days (nominal days, DST)
	// on either side, then each trigger is tested exactly.
	span := time.Duration(reach)*time.Second + 48*time.Hour
	occ, truncated, ok := m.instances(cal, ev, TimeRange{Start: from.Add(-span), End: to.Add(span)}, maxTestInstances)
	if !ok {
		return true
	}
	for _, o := range occ {
		base := o.Start
		if fromEnd {
			base = o.End
		}
		if anyRepeat(offset.add(base), repeats, every, hit) {
			return true
		}
	}
	return truncated
}

// alarmRepeats reads REPEAT and DURATION: none is no repetition; ok is
// false for values pcb cannot place (a DURATION over maxExact).
func alarmRepeats(alarm Component) (repeats int, every time.Duration, ok bool) {
	rp, hasRepeat := alarm.Get("REPEAT")
	dp, hasDur := alarm.Get("DURATION")
	if !hasRepeat || !hasDur {
		return 0, 0, true
	}
	if !isCount(rp.Value) || len(rp.Value) > 4 {
		return 0, 0, false
	}
	d, ok := parseDuration(dp.Value)
	if !ok || d.neg || d.signed() > maxExact {
		return 0, 0, false
	}
	return atoi(rp.Value), time.Duration(d.signed()) * time.Second, true
}

func anyRepeat(t time.Time, repeats int, every time.Duration, hit func(time.Time) bool) bool {
	for i := 0; i <= repeats; i++ {
		if hit(t.Add(time.Duration(i) * every)) {
			return true
		}
	}
	return false
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// add is t moved by d: weeks and days on t's wall clock (nominal, RFC 5545
// §3.3.6), hours, minutes and seconds exactly.
func (d duration) add(t time.Time) time.Time {
	days := int(7*d.weeks + d.days)
	exact := time.Duration(d.hours*3600+d.minutes*60+d.seconds) * time.Second
	if d.neg {
		days, exact = -days, -exact
	}
	return t.AddDate(0, 0, days).Add(exact)
}

// prop: f against c's properties named f.Name, c a child of path's last
// component. A time range on a VEVENT's DTSTART or DTEND tests the value
// of every instance (§9.9), DTEND inferred from DURATION when absent.
func (m matcher) prop(c Component, f PropFilter, path []Component) bool {
	var named []Property
	for _, p := range c.Props() {
		if strings.EqualFold(p.Name, f.Name) {
			named = append(named, p)
		}
	}
	if f.NotDefined {
		return len(named) == 0
	}
	name := strings.ToUpper(f.Name)
	if f.Range != nil && (name == "DTSTART" || name == "DTEND") && strings.EqualFold(c.Name, "VEVENT") && len(path) > 0 {
		if len(named) == 0 {
			if _, ok := c.Get("DURATION"); !ok || name == "DTSTART" {
				return false
			}
			named = []Property{{Name: name}} // the effective DTEND, without parameters
		}
		if !m.instanceValueInRange(path[len(path)-1], c, name == "DTEND", *f.Range) {
			return false
		}
		return slices.ContainsFunc(named, func(p Property) bool { return paramsMatch(p, f.Params) })
	}
	for _, p := range named {
		if m.propMatches(p, f) {
			return true
		}
	}
	return false
}

// instanceValueInRange: the start (or the end) of one instance of ev, a
// VEVENT of cal, is in r, by valueInRange's rule: a DATE-TIME when start
// <= value < end, a DATE when its day overlaps r.
func (m matcher) instanceValueInRange(cal, ev Component, end bool, r TimeRange) bool {
	from, to := r.bounds()
	// An instance whose start or end is in r overlaps r widened back by
	// its length (from DTSTART: a day, for a date) and two days (DST).
	back := 72 * time.Hour
	if end {
		tm, refusal := readTiming(ev, m.loc)
		if refusal != nil {
			return true
		}
		back += time.Duration(tm.days)*24*time.Hour + tm.exact
	}
	occ, truncated, ok := m.instances(cal, ev, TimeRange{Start: from.Add(-back), End: to}, maxTestInstances)
	if !ok {
		return true
	}
	for _, o := range occ {
		at := o.Start
		if end {
			at = o.End
		}
		if o.AllDay {
			if at.Before(to) && resolve(wallOf(at).AddDate(0, 0, 1), at.Location()).After(from) {
				return true
			}
			continue
		}
		if !at.Before(from) && at.Before(to) {
			return true
		}
	}
	return truncated
}

// wallOf is t's wall clock, its fields read as UTC.
func wallOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
}

// paramsMatch: p's parameters match every param-filter (§9.7.3).
func paramsMatch(p Property, filters []ParamFilter) bool {
	for _, pf := range filters {
		v, ok := param(p.Params, pf.Name)
		switch {
		case pf.NotDefined:
			if ok {
				return false
			}
		case !ok, pf.Text != nil && !pf.Text.matches(v):
			return false
		}
	}
	return true
}

func (m matcher) propMatches(p Property, f PropFilter) bool {
	if f.Range != nil && !m.valueInRange(p, *f.Range) {
		return false
	}
	if f.Text != nil && !f.Text.matches(UnescapeText(p.Value)) {
		return false
	}
	return paramsMatch(p, f.Params)
}

// valueInRange: one value of p, a DATE or DATE-TIME property, is in r: a
// DATE-TIME when start <= value < end, a DATE when its day overlaps r.
func (m matcher) valueInRange(p Property, r TimeRange) bool {
	from, to := r.bounds()
	for v := range strings.SplitSeq(p.Value, ",") {
		s, refusal := parseStamp(p, v, m.loc)
		if refusal != nil {
			return true
		}
		at := s.instant()
		if s.date {
			end := resolve(s.wall.AddDate(0, 0, 1), s.frame)
			if at.Before(to) && end.After(from) {
				return true
			}
			continue
		}
		if !at.Before(from) && at.Before(to) {
			return true
		}
	}
	return false
}

// matches applies the collation: i;octet compares bytes, i;ascii-casemap
// folds ASCII letters only (RFC 4790 §9.2).
func (t TextMatch) matches(s string) bool {
	var found bool
	if t.Octet {
		found = strings.Contains(s, t.Text)
	} else {
		found = strings.Contains(asciiLower(s), asciiLower(t.Text))
	}
	return found != t.Negate
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
