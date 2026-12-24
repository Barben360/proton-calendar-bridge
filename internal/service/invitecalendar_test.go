package service

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
)

// guestCalendar is what one guest's calendar holds of a series, from its emails
// alone. It is strict: an email that changes, excludes or brings back a date must
// be no older than what the calendar holds of that date (RFC 5546 §2.1.5), and
// newer than its cancellation.
type guestCalendar struct {
	master ical.Component
	seq    int
	dates  map[int64]*guestDate // those an email said something of, by itself or not
}

// guestDate is a date of a guestCalendar.
type guestDate struct {
	seq       int
	ev        *ical.Component // its own event; nil: as the series has it, or cancelled
	cancelled bool            // alone, by a CANCEL with its RECURRENCE-ID
	gone      bool            // with the whole series
}

// newGuestCalendar is the calendar of a guest who holds the series and the dates
// of evs as they are.
func newGuestCalendar(evs ...ical.Component) *guestCalendar {
	g := &guestCalendar{seq: -1, dates: map[int64]*guestDate{}}
	for _, ev := range evs {
		seq, _ := sequence(ev)
		if rid, ok := ical.RecurrenceID(ev); ok {
			g.dates[rid] = &guestDate{seq: seq, ev: &ev}
		} else {
			g.master, g.seq = ical.TimedExdates(ev), seq
		}
	}
	return g
}

// eventText is what a person sees of ev: its times and its title.
func eventText(ev ical.Component) string {
	var out []string
	for _, name := range []string{"DTSTART", "DTEND", "SUMMARY"} {
		p, _ := ev.Get(name)
		out = append(out, p.Value)
	}
	return strings.Join(out, " ")
}

// at is what the calendar shows on the date rid, "" for nothing.
func (g *guestCalendar) at(rid int64) string {
	if d := g.dates[rid]; d != nil {
		switch {
		case d.cancelled || d.gone:
			return ""
		case d.ev != nil:
			return eventText(*d.ev)
		}
	}
	return ruleText(g.master, rid)
}

// ruleText is what the series shows on the date rid, "" for nothing.
func ruleText(master ical.Component, rid int64) string {
	if master.Name == "" {
		return ""
	}
	ev, ok := ical.OccurrenceAt(master, rid)
	if !ok {
		return ""
	}
	return eventText(ev)
}

// take puts the events of one email in the calendar, and returns why it would
// drop some of it, "" when it takes it all.
func (g *guestCalendar) take(cancel bool, evs []ical.Component) string {
	var dropped []string
	older := func(what string, seq, held int, cancelled bool) {
		if seq < held || seq == held && cancelled {
			dropped = append(dropped, fmt.Sprintf("SEQUENCE %d for %s, held at %d (cancelled %t)", seq, what, held, cancelled))
		}
	}
	day := func(rid int64) string { return time.Unix(rid, 0).In(paris).Format("02") }
	own := map[int64]bool{}
	for _, ev := range evs {
		if rid, ok := ical.RecurrenceID(ev); ok {
			own[rid] = true
		}
	}
	for _, ev := range evs {
		seq, _ := sequence(ev)
		rid, date := ical.RecurrenceID(ev)
		switch {
		case date:
			d := g.dates[rid]
			if d == nil {
				d = &guestDate{seq: g.seq}
				g.dates[rid] = d
			}
			older("the "+day(rid), seq, d.seq, d.cancelled && !cancel)
			*d = guestDate{seq: seq, ev: &ev, cancelled: cancel}
		case cancel:
			older("the series", seq, g.seq, false)
			g.seq = seq
			for _, rid := range sortedKeys(g.dates) {
				older("the "+day(rid), seq, g.dates[rid].seq, false)
			}
			for rid := range g.dates {
				g.dates[rid] = &guestDate{seq: seq, gone: true}
			}
		default:
			older("the series", seq, g.seq, false)
			next := ical.TimedExdates(ev)
			for _, rid := range sortedKeys(g.dates) {
				d := g.dates[rid]
				if own[rid] {
					continue // below
				}
				if is := ruleText(next, rid); is != g.at(rid) {
					older("the "+day(rid), seq, d.seq, d.cancelled)
					*d = guestDate{seq: seq}
				} else if d.gone {
					*d = guestDate{seq: seq}
				} else {
					d.seq = max(d.seq, seq) // said again, as it is
				}
			}
			g.master, g.seq = next, seq
		}
	}
	return strings.Join(dropped, "; ")
}

// differs is where the calendar of the guest email is not what Proton holds, ""
// for nowhere: what the series and each date show, and the SEQUENCE of every row,
// as Proton's web app drops an answer to any other. A date Proton holds without
// guests is nobody's yet.
func (g *guestCalendar) differs(s *stand, email string) string {
	s.t.Helper()
	has := func(ev ical.Component) bool { _, ok := attendeeLine(ev, email); return ok }
	var out []string
	var master ical.Component
	rows := map[int64]ical.Component{}
	for _, r := range s.group().Rows {
		ev, err := ical.MergeEvent(texts(r.Event.Parts))
		if err != nil {
			s.t.Fatal(err)
		}
		if rid, ok := ical.RecurrenceID(ev); ok {
			rows[rid] = ev
		} else {
			master = ical.TimedExdates(ev)
		}
	}
	if !has(master) {
		return ""
	}
	if seq, _ := sequence(master); seq != g.seq {
		out = append(out, fmt.Sprintf("the series at %d, Proton at %d", g.seq, seq))
	}
	rids := map[int64]bool{}
	occ, _, err := ical.Expand(ical.WithoutExdates(master), nil, beginning, farFuture, paris, 50)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, o := range occ {
		rids[o.Start.Unix()] = true
	}
	for rid := range g.dates {
		rids[rid] = true
	}
	for rid := range rows {
		rids[rid] = true
	}
	for _, rid := range sortedKeys(rids) {
		day := time.Unix(rid, 0).In(paris).Format("02")
		want := ruleText(master, rid)
		if ev, ok := rows[rid]; ok {
			if !has(ev) {
				continue
			}
			want = eventText(ev)
			held := g.seq
			if d := g.dates[rid]; d != nil {
				held = d.seq
			}
			if seq, _ := sequence(ev); held != seq {
				out = append(out, fmt.Sprintf("the %s at %d, Proton at %d", day, held, seq))
			}
		}
		if got := g.at(rid); got != want {
			out = append(out, fmt.Sprintf("the %s shows %q, Proton %q", day, got, want))
		}
	}
	return strings.Join(out, "; ")
}

// The simulated calendar itself: it takes what a real one does, and no more.
func TestGuestCalendar(t *testing.T) {
	events := func(blocks ...[]string) []ical.Component {
		cals, err := ical.Parse([]byte(cal(blocks...)))
		if err != nil {
			t.Fatal(err)
		}
		var out []ical.Component
		for _, it := range cals[0].Items {
			if it.Comp != nil && it.Comp.Name == "VEVENT" {
				out = append(out, *it.Comp)
			}
		}
		return out
	}
	at := func(seq string, lines []string) []string {
		return with(t, lines, map[string]string{"SEQUENCE:2": "SEQUENCE:" + seq})
	}
	for _, c := range []struct {
		name   string
		cancel bool
		evs    []ical.Component
		taken  bool
	}{
		{"an older series that excludes the date", false, events(at("3", seriesSent(exdate(29)))), false},
		{"an older series that puts it back", false, events(at("3", seriesSent())), false},
		{"an older series that holds it as it is", false, events(at("3", seriesSent()), at("4", dateSent(29))), true},
		{"a newer series that excludes it", false, events(at("5", seriesSent(exdate(29)))), true},
		{"an older cancellation of all", true, events(at("3", seriesSent())), false},
		{"an older date", false, events(at("3", dateSent(29))), false},
		{"another date", false, events(at("2", dateSent(22))), true},
		{"another date under the series", false, events(at("1", dateSent(22))), false},
	} {
		g := newGuestCalendar(events(seriesSent(), at("4", dateSent(29)))...)
		if dropped := g.take(c.cancel, c.evs); (dropped == "") != c.taken {
			t.Errorf("%s: %q, want it taken: %t", c.name, dropped, c.taken)
		}
	}
	g := newGuestCalendar(events(seriesSent())...)
	if dropped := g.take(true, events(at("3", with(t, dateSent(29), nil)))); dropped != "" || g.at(*rid(29)) != "" {
		t.Errorf("the 29th cancelled: %q, shows %q", dropped, g.at(*rid(29)))
	}
	if g.take(false, events(at("3", dateSent(29)))) == "" {
		t.Error("a date is brought back at its cancellation's SEQUENCE")
	}
}
