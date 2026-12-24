package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// wholeSeries is the series' key in a guestCalendar, beside its dates'.
const wholeSeries = int64(-1)

// guestCalendar is what one guest's calendar knows of a meeting from its emails:
// the SEQUENCE it holds of the series and of each date it was told of, and which
// of them are cancelled. A calendar drops an email older than what it holds (RFC
// 5546 §2.1.5), and one that is no newer than a cancellation.
type guestCalendar struct {
	held      map[int64]int
	cancelled map[int64]bool
}

func newGuestCalendar() *guestCalendar {
	return &guestCalendar{held: map[int64]int{}, cancelled: map[int64]bool{}}
}

// take puts the events of one email in the calendar, and returns why it would
// drop some of it, "" when it takes it all.
func (g *guestCalendar) take(cancel bool, evs []ical.Component) string {
	var dropped []string
	set := func(key, over int64, seq int, cancel bool) { // cancel: of the date alone
		was, known := g.held[over]
		if known && (seq < was || seq == was && g.cancelled[over] && !cancel) {
			dropped = append(dropped, fmt.Sprintf("SEQUENCE %d after %d (cancelled %t) for %d", seq, was, g.cancelled[over], over))
		}
		g.held[key], g.cancelled[key] = seq, cancel
	}
	apart := map[int64]bool{} // the dates the email holds themselves
	for _, ev := range evs {
		if rid, ok := ical.RecurrenceID(ev); ok {
			apart[rid] = true
		}
	}
	for _, ev := range evs {
		seq, _ := sequence(ev)
		rid, date := ical.RecurrenceID(ev)
		if !date {
			for _, known := range sortedKeys(g.held) {
				if known == wholeSeries || cancel || !apart[known] && !ical.Excludes(ev, known) {
					set(known, known, seq, false)
				}
			}
			g.held[wholeSeries] = seq
			continue
		}
		over := rid
		if _, known := g.held[rid]; !known {
			over = wholeSeries
		}
		set(rid, over, seq, cancel)
	}
	return strings.Join(dropped, "; ")
}

// Ruling R31: saves in a row, each guest's calendar taking every email of them.
// What the journal keeps between two is WritePlan.LastTold and a delete's
// SEQUENCE.
func TestPlanInviteSequenceNeverGoesDown(t *testing.T) {
	const m = "15T10 COUNT=10"
	hour := map[string]string{"DTSTART;TZID=Europe/Paris:20261129T120000": "DTSTART;TZID=Europe/Paris:20261129T140000", "DTEND;TZID=Europe/Paris:20261129T130000": "DTEND;TZID=Europe/Paris:20261129T150000"}
	retitled := map[string]string{"SUMMARY:Standup": summaryEdit}
	cut := map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY;UNTIL=20261206T090000Z"}
	noCat := map[string]string{catServed: ""}
	var seven []string
	for i := range 7 {
		seven = append(seven, "EXDATE;TZID=Europe/Paris:"+time.Date(2026, 11, 15+7*i, 10, 0, 0, 0, paris).Format("20060102T150405"))
	}
	type step struct {
		body [][]string // nil: the delete
		want string     // toldOf, then vevents of each email
	}
	plain := [][]string{seriesSent()}
	moved := [][]string{seriesSent(), dateSent(29)}
	again := [][]string{seriesSent(), with(t, dateSent(29), hour)}
	deleted := [][]string{seriesSent(exdate(29))}
	for _, c := range []struct {
		name  string
		rows  []seed
		steps []step
	}{
		{"move, undo, move", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{plain, "update@29:bob,cat:title+time+description [29#4 29T10]"},
			{moved, "update@29:bob,cat:title+time+description [29#5 29T12]"},
			{again, "update@29:bob,cat:time [29#6 29T14]"},
		}},
		{"move, move, undo, delete", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{plain, "update@29:bob,cat:title+time+description [29#5 29T10]"},
			{nil, "cancel:bob,cat [series#6 " + m + "]"},
			{[][]string{seriesSent(danSent)}, "request:bob,cat,dan [series#7 " + m + "]"},
		}},
		{"delete, undo, delete", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{plain, "update@29:bob,cat:time [29#4 29T10]"},
			{deleted, "cancel@29:bob,cat [29#5 29T10]"},
			{moved, "update@29:bob,cat:title+time+description [29#6 29T12]"},
		}},
		{"a moved date deleted, then back with the series moved", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{deleted, "cancel@29:bob,cat [29#5 29T14]"},
			{[][]string{with(t, seriesSent(), cut)}, "update:bob,cat:time [series#6 15T10 UNTIL=20261206T090000Z]"},
		}},
		{"the series retitled as a date is dropped", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{[][]string{with(t, seriesSent(), retitled)}, "update:bob,cat:title [series#5 " + m + "]"},
			{moved, "update:bob,cat:title [series#5 " + m + " 29#6 29T12]"},
		}},
		{"the series retitled as a date stays deleted, then with it back", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{[][]string{with(t, seriesSent(exdate(29)), retitled)}, "update:bob,cat:title [series#2 " + m + " -29]"},
			{plain, "update:bob,cat:title [series#4 " + m + "]"},
			{[][]string{with(t, seriesSent(), retitled)}, "update:bob,cat:title [series#4 " + m + "]"},
		}},
		{"a date put back in place, dropped, then moved", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{[][]string{seriesSent(), asSeries(t)}, "update@29:bob,cat:title+time+description [29#4 29T10]"},
			{plain, "nobody"},
			{moved, "update@29:bob,cat:title+time+description [29#5 29T12]"},
		}},
		{"a guest off and on again once a date was moved twice", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{[][]string{with(t, seriesSent(), noCat), with(t, dateSent(29), merged(noCat, hour))}, "cancel:cat [series#4 " + m + "]"},
			{again, "request:cat [series#4 " + m + " 29#4 29T14]"},
		}},
		{"a guest off and on again once a date was deleted", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{deleted, "cancel@29:bob,cat [29#4 29T12]"},
			{[][]string{with(t, seriesSent(exdate(29)), noCat)}, "cancel:cat [series#5 " + m + "]"},
			{deleted, "request:cat [series#5 " + m + " -29]"},
			{plain, "update@29:bob,cat:time [29#5 29T10]"},
		}},
		{"a date moved, then seven deleted at once, then all back", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{[][]string{seriesSent(seven...)}, "update:bob,cat:time [series#5 " + m + " -15 -22 -29 -06 -13 -20 -27]"},
			{plain, "update:bob,cat:time [series#7 " + m + "]"},
			{deleted, "cancel@29:bob,cat [29#8 29T10]"},
		}},
		// Nothing says at what SEQUENCE the web app cancelled it: one above the
		// series' as far as is known.
		{"a date deleted in the web app", []seed{seriesSeed(exdate(29))}, []step{
			{plain, "update@29:bob,cat:time [29#4 29T10]"},
			{deleted, "cancel@29:bob,cat [29#5 29T10]"},
		}},
		{"a date deleted in the web app, back with a title", []seed{seriesSeed(exdate(29))}, []step{
			{[][]string{with(t, seriesSent(), retitled)}, "update:bob,cat:title [series#4 " + m + "]"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &stand{t: t, rows: []cache.StoredRow{seriesSeed().row(t)}}
			guests := map[string]*guestCalendar{}
			if c.rows != nil {
				s.rows = []cache.StoredRow{c.rows[0].row(t)}
				for _, name := range []string{"bob@x.test", "cat@x.test"} { // as the web app cancelled it
					g := newGuestCalendar()
					g.held[wholeSeries], g.held[*rid(29)], g.cancelled[*rid(29)] = 2, 3, true
					guests[name] = g
				}
			}
			d := inviteDefaults(t)
			d.LeastDates = map[int64]int{}
			for i, step := range c.steps {
				d.Now = d.Now.Add(time.Minute)
				var p WritePlan
				var err error
				g := Group{UID: planUID}
				if len(s.rows) > 0 {
					g = s.group()
				}
				if step.body == nil {
					p, err = PlanDeleteTelling(g, d)
				} else {
					p, err = Plan(g, parse(t, cal(step.body...)), d)
				}
				if err != nil {
					t.Fatalf("save %d: %v", i+1, err)
				}
				got := toldOf(p.Invite)
				if p.Invite != nil {
					for _, g := range p.Invite.Groups {
						got += " " + fmt.Sprint(vevents(t, email(t, g, d)))
						for _, to := range g.To {
							if guests[to] == nil {
								guests[to] = newGuestCalendar()
							}
							if dropped := guests[to].take(g.Kind == mail.KindCancel, g.Events); dropped != "" {
								t.Errorf("save %d: %s's calendar drops the email: %s", i+1, to, dropped)
							}
							if g.Kind == mail.KindCancel && step.body == nil {
								seq, _ := sequence(g.Events[0])
								d.LeastSequence = max(d.LeastSequence, seq+1)
							}
						}
					}
				}
				if got != step.want {
					t.Errorf("save %d: told\n%s\nwant\n%s", i+1, got, step.want)
				}
				s.write(p, d)
				for _, date := range p.LastTold {
					if date.UID != planUID || !date.Until.After(d.Now) {
						t.Errorf("save %d: keeps %+v, want this meeting's date until it is over", i+1, date)
					}
					d.LeastDates[*date.RecurrenceID] = max(d.LeastDates[*date.RecurrenceID], date.Sequence+1)
				}
			}
		})
	}
}

// The row of a date without one of its own never starts under what its guests
// were told, even when nobody is told of it now.
func TestPlanInviteNewRowOfADateToldBefore(t *testing.T) {
	d := inviteDefaults(t)
	d.LeastDates = map[int64]int{*rid(29): 7}
	s := &stand{t: t, rows: []cache.StoredRow{seriesSeed().row(t)}}
	p, err := Plan(s.group(), parse(t, cal(seriesSent(), with(t, asSeries(t), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}))), d)
	if err != nil || p.Invite != nil {
		t.Fatalf("told %q, %v; want nobody", toldOf(p.Invite), err)
	}
	s.write(p, d)
	if got := s.holds(); !slices.Equal(got, []string{"series#2 15T10 COUNT=10 bob=3 cat=1", "29#7 29T10 bob=3 cat=1"}) {
		t.Errorf("Proton holds %q, want the date at 7", got)
	}
}

// A series made again under a UID whose dates were told of is newer than them,
// even when no cancellation of the whole is known.
func TestPlanInviteNewSeriesIsNewerThanItsDates(t *testing.T) {
	d := inviteDefaults(t)
	d.LeastDates = map[int64]int{*rid(29): 7}
	p, err := Plan(Group{UID: planUID}, parse(t, cal(append(seriesBody("SEQUENCE:0"), organizerLine, danSent))), d)
	if err != nil || p.Invite == nil {
		t.Fatalf("told %q, %v", toldOf(p.Invite), err)
	}
	if got := vevents(t, email(t, p.Invite.Groups[0], d)); !slices.Equal(got, []string{"series#7 15T10 COUNT=10"}) {
		t.Errorf("dan is told %q, want SEQUENCE 7", got)
	}
}

// N4: one record of each thing told, the highest number until the latest end; a
// run in progress keeps its own, which it may take back.
func TestMergeTold(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 11, n, 0, 0, 0, 0, time.UTC) }
	x, sameX, y := int64(1), int64(1), int64(2)
	got := mergeTold([]store.LastTold{
		{UID: "a", RecurrenceID: &x, Sequence: 3, Until: day(9)},
		{UID: "a", RecurrenceID: &sameX, Sequence: 2, Until: day(12)},
		{UID: "a", Sequence: 4, Until: day(9)},
		{UID: "a", RecurrenceID: &y, Sequence: 1, Until: day(9)},
		{UID: "b", RecurrenceID: &x, Sequence: 1, Until: day(9)},
		{Run: "r", UID: "a", RecurrenceID: &x, Sequence: 5, Until: day(9)},
		{UID: "a", Sequence: 6, Until: day(8)},
	})
	var out []string
	for _, d := range got {
		rid := int64(0)
		if d.RecurrenceID != nil {
			rid = *d.RecurrenceID
		}
		out = append(out, fmt.Sprintf("%s%s/%d#%d until %d", d.Run, d.UID, rid, d.Sequence, d.Until.Day()))
	}
	want := []string{"a/1#3 until 12", "a/0#6 until 9", "a/2#1 until 9", "b/1#1 until 9", "ra/1#5 until 9"}
	if !slices.Equal(out, want) {
		t.Errorf("kept %q, want %q", out, want)
	}
}
