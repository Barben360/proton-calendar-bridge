package ical

import (
	"cmp"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A VTIMEZONE read by its own rules (RFC 5545 §3.6.5), for the timezone
// element of a CalDAV query (RFC 4791 §9.8: the server relies on the
// VTIMEZONE sent, not on a zone of its own that has the same name). Its
// observances become a Go zone: each STANDARD or DAYLIGHT starts at its
// DTSTART, a local time of the offset in force before it (TZOFFSETFROM),
// and repeats by its RRULE or RDATEs; the zone is built as TZif data, the
// format Go's time package reads, so every reader of a zone (resolve, DST
// gaps) works on it unchanged.

var (
	// errNoZone: the text is not one VCALENDAR holding one valid VTIMEZONE.
	errNoZone = errors.New("ical: not one valid VTIMEZONE")
	// errZoneRule: a valid observance of a form pcb does not read (an RRULE
	// other than the yearly ones zones use, a PERIOD RDATE).
	errZoneRule = errors.New("ical: a VTIMEZONE rule pcb does not read")
)

// Zone is the zone of a CalDAV timezone element: an iCalendar object
// holding exactly one VTIMEZONE, read by its observances. One whose rules
// pcb cannot read is named by its TZID (Thunderbird's Mozilla prefix
// removed) or X-LIC-LOCATION when Go knows that zone; else it is an error.
func Zone(data []byte) (*time.Location, error) {
	top, err := Parse(data)
	if err != nil || len(top) != 1 || !strings.EqualFold(top[0].Name, "VCALENDAR") {
		return nil, errNoZone
	}
	tzs := top[0].Subs("VTIMEZONE")
	if len(tzs) != 1 {
		return nil, errNoZone
	}
	tzid, ok := tzs[0].Get("TZID")
	if !ok || strings.TrimSpace(tzid.Value) == "" {
		return nil, errNoZone
	}
	loc, err := zoneOf(strings.TrimSpace(tzid.Value), tzs[0])
	if !errors.Is(err, errZoneRule) {
		return loc, err
	}
	for _, name := range []string{"TZID", "X-LIC-LOCATION"} {
		if p, ok := tzs[0].Get(name); ok {
			if loc, _, ok := location(strings.TrimSpace(p.Value)); ok {
				return loc, nil
			}
		}
	}
	return nil, err
}

// The years a VTIMEZONE's transitions are kept for: of those before
// zoneFirstYear only the last, moved to its start (the offset then in
// force); the last one before zoneLastYear holds after it.
const (
	zoneFirstYear = 1800
	zoneLastYear  = 2200
)

// zoneType is a TZif local time type: its UTC offset in seconds, DST, name.
type zoneType struct {
	offset int
	dst    bool
	name   string
}

// transition is an onset: at Unix second at, from offset from to typ.
type transition struct {
	at   int64
	from int
	typ  zoneType
}

// zoneOf builds the zone of tz, named name.
func zoneOf(name string, tz Component) (*time.Location, error) {
	var all []transition
	observances := 0
	for _, it := range tz.Items {
		if it.Comp == nil {
			continue
		}
		kind := strings.ToUpper(it.Comp.Name)
		if kind != "STANDARD" && kind != "DAYLIGHT" {
			continue
		}
		if observances++; observances > maxObservances {
			return nil, errZoneRule
		}
		ts, err := onsets(*it.Comp, kind == "DAYLIGHT")
		if err != nil {
			return nil, err
		}
		all = append(all, ts...)
	}
	if observances == 0 {
		return nil, errNoZone
	}
	slices.SortStableFunc(all, func(a, b transition) int { return cmp.Compare(a.at, b.at) })
	if len(all) == 0 {
		return nil, errZoneRule // no onset within the years walked
	}
	// Before the years walked, only the last onset counts: it sets the
	// offset in force when they start.
	first := time.Date(zoneFirstYear, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if i := slices.IndexFunc(all, func(t transition) bool { return t.at >= first }); i != 0 {
		if i < 0 {
			i = len(all)
		}
		all = all[i-1:]
		all[0].at = first
	}
	return time.LoadLocationFromTZData(name, tzif(all))
}

// observance is a STANDARD or DAYLIGHT, read.
type observance struct {
	start    time.Time // DTSTART's wall clock, fields read as UTC
	from, to int       // TZOFFSETFROM, TZOFFSETTO, seconds
	typ      zoneType  // TZOFFSETTO, DST, TZNAME
}

// onsets lists the transitions of one observance: from its DTSTART, by its
// RRULE and RDATEs, within the years walked.
func onsets(c Component, dst bool) ([]transition, error) {
	o, err := readObservance(c, dst)
	if err != nil {
		return nil, err
	}
	walls := []time.Time{o.start}
	if p, ok := c.Get("RRULE"); ok {
		more, err := yearlyOnsets(p.Value, o)
		if err != nil {
			return nil, err
		}
		walls = append(walls, more...)
	}
	for _, p := range c.Props() {
		if !strings.EqualFold(p.Name, "RDATE") {
			continue
		}
		if v, _ := param(p.Params, "VALUE"); v != "" && !strings.EqualFold(v, "DATE-TIME") {
			return nil, errZoneRule
		}
		for v := range strings.SplitSeq(p.Value, ",") {
			w, err := time.Parse(localLayout, v)
			if err != nil || len(v) != len(localLayout) {
				return nil, errNoZone
			}
			walls = append(walls, w)
		}
	}
	var out []transition
	for _, w := range walls {
		if w.Year() > zoneLastYear {
			continue
		}
		out = append(out, transition{at: w.Unix() - int64(o.from), from: o.from, typ: o.typ})
	}
	return out, nil
}

func readObservance(c Component, dst bool) (observance, error) {
	ds, ok1 := c.Get("DTSTART")
	from, ok2 := c.Get("TZOFFSETFROM")
	to, ok3 := c.Get("TZOFFSETTO")
	if !ok1 || !ok2 || !ok3 {
		return observance{}, errNoZone
	}
	// DTSTART is a local time without TZID (RFC 5545 §3.6.5).
	start, err := time.Parse(localLayout, ds.Value)
	if err != nil || len(ds.Value) != len(localLayout) {
		return observance{}, errNoZone
	}
	o := observance{start: start}
	var ok bool
	if o.from, ok = utcOffset(from.Value); !ok {
		return observance{}, errNoZone
	}
	if o.to, ok = utcOffset(to.Value); !ok {
		return observance{}, errNoZone
	}
	o.typ = zoneType{offset: o.to, dst: dst}
	if n, ok := c.Get("TZNAME"); ok {
		o.typ.name = n.Value
	}
	return o, nil
}

// utcOffset reads a UTC-OFFSET (RFC 5545 §3.3.14): ±HHMM or ±HHMMSS.
func utcOffset(v string) (int, bool) {
	if len(v) != 5 && len(v) != 7 || v[0] != '+' && v[0] != '-' {
		return 0, false
	}
	n := 0
	for i, unit := range []int{3600, 60, 1} {
		if 1+2*i >= len(v) {
			break
		}
		part, err := strconv.Atoi(v[1+2*i : 3+2*i])
		if limit := []int{23, 59, 59}[i]; err != nil || part < 0 || part > limit {
			return 0, false
		}
		n += part * unit
	}
	if v[0] == '-' {
		n = -n
	}
	return n, true
}

// yearlyOnsets lists the onsets after DTSTART of an observance's RRULE, in
// the forms zones use: FREQ=YEARLY, INTERVAL 1, one BYMONTH (DTSTART's
// when none), and either one BYDAY with an ordinal (-1SU, 2SU), a BYDAY
// weekday with its BYMONTHDAY days (SU;BYMONTHDAY=8,…,14), one BYMONTHDAY,
// or neither (DTSTART's day); UNTIL or COUNT. Any other form is
// errZoneRule.
func yearlyOnsets(text string, o observance) ([]time.Time, error) {
	parts := map[string]string{}
	for kv := range strings.SplitSeq(text, ";") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, errNoZone
		}
		parts[strings.ToUpper(k)] = strings.ToUpper(v)
	}
	if parts["FREQ"] != "YEARLY" || parts["INTERVAL"] != "" && parts["INTERVAL"] != "1" {
		return nil, errZoneRule
	}
	for k := range parts {
		switch k {
		case "FREQ", "INTERVAL", "BYMONTH", "BYDAY", "BYMONTHDAY", "UNTIL", "COUNT", "WKST":
		default:
			return nil, errZoneRule
		}
	}
	month := o.start.Month()
	if v := parts["BYMONTH"]; v != "" {
		m, err := strconv.Atoi(v)
		if err != nil || m < 1 || m > 12 {
			return nil, errZoneRule
		}
		month = time.Month(m)
	}
	day, err := zoneDay(parts["BYDAY"], parts["BYMONTHDAY"], o.start)
	if err != nil {
		return nil, err
	}
	count := 0
	if v := parts["COUNT"]; v != "" {
		if count, err = strconv.Atoi(v); err != nil || count < 1 {
			return nil, errNoZone
		}
	}
	past, err := zoneUntil(parts["UNTIL"], o)
	if err != nil {
		return nil, err
	}
	h, mi, s := o.start.Clock()
	var out []time.Time
	for y, n := o.start.Year(), 1; y <= zoneLastYear && (count == 0 || n < count); y++ {
		d := day(y, month)
		if d == 0 {
			continue
		}
		w := time.Date(y, month, d, h, mi, s, 0, time.UTC)
		if !w.After(o.start) {
			continue
		}
		if past(w) {
			break
		}
		n++
		out = append(out, w)
	}
	return out, nil
}

// zoneDay returns the day of month the rule takes in a year and month (0:
// none that month).
func zoneDay(byday, bymonthday string, start time.Time) (func(int, time.Month) int, error) {
	var days []int
	if bymonthday != "" {
		for v := range strings.SplitSeq(bymonthday, ",") {
			d, err := strconv.Atoi(v)
			if err != nil || d < 1 || d > 31 {
				return nil, errZoneRule
			}
			days = append(days, d)
		}
	}
	valid := func(y int, m time.Month, d int) bool {
		return d <= time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
	}
	if byday == "" {
		switch len(days) {
		case 0:
			days = []int{start.Day()}
		case 1:
		default:
			return nil, errZoneRule
		}
		return func(y int, m time.Month) int {
			if valid(y, m, days[0]) {
				return days[0]
			}
			return 0
		}, nil
	}
	if strings.Contains(byday, ",") || len(byday) < 2 {
		return nil, errZoneRule
	}
	wd, ok := weekdayOf[byday[len(byday)-2:]]
	if !ok {
		return nil, errZoneRule
	}
	ordinal := 0
	if num := byday[:len(byday)-2]; num != "" {
		n, err := strconv.Atoi(num)
		if err != nil || n == 0 || n < -5 || n > 5 || len(days) > 0 {
			return nil, errZoneRule
		}
		ordinal = n
	}
	switch {
	case ordinal == 0 && len(days) == 0:
		return nil, errZoneRule // every such weekday of the month
	case ordinal == 0:
		return func(y int, m time.Month) int {
			for _, d := range days {
				if valid(y, m, d) && time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Weekday() == wd {
					return d
				}
			}
			return 0
		}, nil
	}
	return func(y int, m time.Month) int {
		last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
		first := 1 + (int(wd)-int(time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).Weekday())+7)%7
		d := first + 7*(ordinal-1)
		if ordinal < 0 {
			d = first + 7*((last-first)/7) + 7*(ordinal+1)
		}
		if d < 1 || d > last {
			return 0
		}
		return d
	}, nil
}

// zoneUntil reads an observance's UNTIL: past reports whether an onset at
// wall clock w comes after it. A UTC UNTIL compares as an instant (the
// onset read with TZOFFSETFROM), a local or DATE one as a wall clock.
func zoneUntil(v string, o observance) (func(time.Time) bool, error) {
	switch {
	case v == "":
		return func(time.Time) bool { return false }, nil
	case len(v) == 8:
		d, err := time.Parse(dateLayout, v)
		if err != nil {
			return nil, errNoZone
		}
		return func(w time.Time) bool { return !w.Before(d.AddDate(0, 0, 1)) }, nil
	case len(v) == 16 && v[15] == 'Z':
		u, err := time.Parse(localLayout, v[:15])
		if err != nil {
			return nil, errNoZone
		}
		return func(w time.Time) bool { return w.Add(-time.Duration(o.from) * time.Second).After(u) }, nil
	}
	u, err := time.Parse(localLayout, v)
	if err != nil || len(v) != len(localLayout) {
		return nil, errNoZone
	}
	return func(w time.Time) bool { return w.After(u) }, nil
}

// zoneStart is the Unix second of the TZif transition that sets the
// offset in force before the first onset: year 1.
var zoneStart = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix()

// Caps on what one VTIMEZONE may build: its observances and the length of
// a TZNAME (a longer one is replaced by the offset).
const (
	maxObservances = 64
	maxZoneName    = 16
)

// tzif encodes the transitions, sorted, as TZif version 2 data (RFC 8536):
// an empty version 1 block, then 64-bit transitions. A first transition at
// year 1 sets the offset in force before the first onset (its
// TZOFFSETFROM, named as the observance that ends at it, if any).
func tzif(ts []transition) []byte {
	first := zoneType{offset: ts[0].from}
	for _, t := range ts {
		if t.typ.offset == first.offset {
			first = t.typ
			break
		}
	}
	var (
		types []zoneType
		index = map[zoneType]int{}
		times []int64
		which []byte
	)
	for _, t := range slices.Concat([]transition{{at: zoneStart, typ: first}}, ts) {
		if t.typ.name == "" || len(t.typ.name) > maxZoneName {
			t.typ.name = offsetName(t.typ.offset)
		}
		i, ok := index[t.typ]
		if !ok {
			i = len(types)
			index[t.typ] = i
			types = append(types, t.typ)
		}
		if len(which) > 0 && int(which[len(which)-1]) == i {
			continue
		}
		times = append(times, t.at)
		which = append(which, byte(i)) //nolint:gosec // G115: types ≤ maxObservances+1 < 256
	}
	// Names are indexed by a byte: the first is the empty name, which a
	// name that no longer fits takes.
	chars := []byte{0}
	nameAt := map[string]byte{"": 0}
	for _, t := range types {
		if _, ok := nameAt[t.name]; !ok && len(chars)+len(t.name)+1 <= 256 {
			nameAt[t.name] = byte(len(chars)) //nolint:gosec // G115: under 256, checked just above
			chars = append(append(chars, t.name...), 0)
		}
	}
	header := func(b []byte, timecnt, typecnt, charcnt int) []byte {
		b = append(b, "TZif2"...)
		b = append(b, make([]byte, 15)...)
		for _, n := range []int{0, 0, 0, timecnt, typecnt, charcnt} { // isut, isstd, leap, time, type, char
			b = binary.BigEndian.AppendUint32(b, uint32(n)) //nolint:gosec // G115: counts bounded by maxObservances and the years walked
		}
		return b
	}
	b := header(nil, 0, 0, 0)
	b = header(b, len(times), len(types), len(chars))
	for _, at := range times {
		b = binary.BigEndian.AppendUint64(b, uint64(at)) //nolint:gosec // G115: a two's-complement Unix time, as TZif stores it
	}
	b = append(b, which...)
	for _, t := range types {
		b = binary.BigEndian.AppendUint32(b, uint32(int32(t.offset))) //nolint:gosec // G115: an offset within ±24 h
		dst := byte(0)
		if t.dst {
			dst = 1
		}
		b = append(b, dst, nameAt[t.name])
	}
	return append(b, chars...)
}

// offsetName names an offset as "+0100" (or "+013045").
func offsetName(sec int) string {
	sign := "+"
	if sec < 0 {
		sign, sec = "-", -sec
	}
	name := sign + twoDigits(sec/3600) + twoDigits(sec/60%60)
	if sec%60 != 0 {
		name += twoDigits(sec % 60)
	}
	return name
}

func twoDigits(n int) string { return strconv.Itoa(100 + n)[1:] }
