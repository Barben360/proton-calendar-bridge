package service

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// Ruling R31: saves in a row, each guest's calendar taking every email of them.
// What the journal keeps between two is WritePlan.LastTold and a delete's
// SEQUENCE.
func TestPlanInviteSequenceNeverGoesDown(t *testing.T) {
	const m, cutM = "15T10 COUNT=10", "15T10 UNTIL=20261206T090000Z"
	served := exceptionBody(22, "SEQUENCE:3") // bareX's row as pcb serves it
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
	danForCat := [][]string{with(t, seriesSent(exdate(29), danSent), noCat)}
	for _, c := range []struct {
		name  string
		rows  []seed // nil: the series alone; else one that excludes a date, cancelled at 3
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
			{[][]string{with(t, seriesSent(), noCat), with(t, dateSent(29), merged(noCat, hour))}, "cancel:cat [series#5 " + m + "]"},
			{again, "update:bob request:cat [series#5 " + m + " 29#5 29T14] [series#5 " + m + " 29#5 29T14]"},
			{[][]string{with(t, seriesSent(), cut), with(t, dateSent(29), hour)}, "update:bob,cat:time [series#6 " + cutM + " 29#6 29T14]"},
		}},
		{"a guest off and on again once a date was deleted", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{deleted, "cancel@29:bob,cat [29#4 29T12]"},
			{[][]string{with(t, seriesSent(exdate(29)), noCat)}, "cancel:cat [series#5 " + m + "]"},
			{deleted, "update:bob request:cat [series#5 " + m + " -29] [series#5 " + m + " -29]"},
			{plain, "update@29:bob,cat:time [29#7 29T10]"},
			{[][]string{with(t, seriesSent(), cut)}, "update:bob,cat:time [series#8 " + cutM + "]"},
		}},
		{"a guest off once a date was moved, then the series moved", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{[][]string{with(t, seriesSent(), noCat), with(t, dateSent(29), noCat)}, "cancel:cat [series#4 " + m + "]"},
			{[][]string{with(t, seriesSent(), merged(noCat, cut)), with(t, dateSent(29), noCat)}, "update:bob:time [series#5 " + cutM + " 29#5 29T12]"},
			{[][]string{with(t, seriesSent(), cut), dateSent(29)}, "request:cat [series#5 " + cutM + " 29#5 29T12]"},
		}},
		{"a guest off and on again, then a date moved and the other off", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{[][]string{with(t, seriesSent(), noCat), with(t, dateSent(29), noCat)}, "cancel:cat [series#4 " + m + "]"},
			{moved, "update:bob request:cat [series#4 " + m + " 29#4 29T12] [series#4 " + m + " 29#4 29T12]"},
			{again, "update@29:bob,cat:time [29#5 29T14]"},
			{[][]string{with(t, seriesSent(), map[string]string{bobServed: ""}), with(t, dateSent(29), merged(hour, map[string]string{bobServed: ""}))}, "cancel:bob [series#6 " + m + "]"},
			{[][]string{with(t, seriesSent(), map[string]string{bobServed: "", "SUMMARY:Standup": summaryEdit}), with(t, dateSent(29), merged(hour, map[string]string{bobServed: ""}))},
				"update:cat:title [series#7 " + m + " 29#7 29T14]"},
		}},
		// The one who comes back is invited at the number kept, once: it then is the
		// row's, and no later swap tells bob anything.
		{"two guests swapped five times once a date was deleted", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{danForCat, "cancel:cat request:dan [series#4 " + m + "] [series#2 " + m + " -29]"},
			{deleted, "cancel:dan update:bob request:cat [series#4 " + m + "] [series#4 " + m + " -29] [series#4 " + m + " -29]"},
			{danForCat, "cancel:cat request:dan [series#4 " + m + "] [series#4 " + m + " -29]"},
			{deleted, "cancel:dan request:cat [series#4 " + m + "] [series#4 " + m + " -29]"},
			{danForCat, "cancel:cat request:dan [series#4 " + m + "] [series#4 " + m + " -29]"},
		}},
		{"a guest replaced once a date was deleted, the date back, the series moved", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{danForCat, "cancel:cat request:dan [series#4 " + m + "] [series#2 " + m + " -29]"},
			{[][]string{with(t, seriesSent(danSent), noCat)}, "update@29:bob,dan:time [29#4 29T10]"},
			{[][]string{with(t, seriesSent(danSent), merged(noCat, cut))}, "update:bob,dan:time [series#5 " + cutM + "]"},
		}},
		// Cat's cancellation is above the date she has as cancelled: nothing else says,
		// when she is back, that the date is too.
		{"a guest off once a date was deleted, the date back, then the guest", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{[][]string{with(t, seriesSent(exdate(29)), noCat)}, "cancel:cat [series#4 " + m + "]"},
			{[][]string{with(t, seriesSent(), noCat)}, "update@29:bob:time [29#4 29T10]"},
			{plain, "update:bob request:cat [series#5 " + m + "] [series#5 " + m + "]"},
		}},
		{"a guest off once a date was deleted, then both back at once", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{[][]string{with(t, seriesSent(exdate(29)), noCat)}, "cancel:cat [series#4 " + m + "]"},
			{plain, "update:bob:time request:cat [series#4 " + m + "] [series#4 " + m + "]"},
		}},
		{"a guest added once a date was moved and undone, then the series moved", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{plain, "update@29:bob,cat:title+time+description [29#5 29T10]"},
			{[][]string{seriesSent(danSent)}, "request:dan [series#2 " + m + "]"},
			{[][]string{with(t, seriesSent(danSent), cut)}, "update:bob,cat,dan:time [series#6 " + cutM + "]"},
		}},
		{"a guest off and on again as a date told above is on the rule", nil, []step{
			{[][]string{with(t, seriesSent(), noCat)}, "cancel:cat [series#2 " + m + "]"},
			{[][]string{with(t, seriesSent(), noCat), with(t, dateSent(29), noCat)}, "update@29:bob:title+time+description [29#3 29T12]"},
			{plain, "request:cat update@29:bob:title+time+description [series#2 " + m + "] [29#4 29T10]"},
		}},
		{"the series retitled as a date moved and undone is deleted", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{plain, "update@29:bob,cat:title+time+description [29#5 29T10]"},
			{[][]string{with(t, seriesSent(exdate(29)), retitled)}, "update:bob,cat:title [series#6 " + m + " -29]"},
		}},
		{"seven deleted at once, one of them moved and undone", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{plain, "update@29:bob,cat:title+time+description [29#4 29T10]"},
			{[][]string{seriesSent(seven...)}, "update:bob,cat:time [series#5 " + m + " -15 -22 -29 -06 -13 -20 -27]"},
		}},
		{"a date deleted, the series moved, the date back", nil, []step{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{[][]string{with(t, seriesSent(exdate(29)), cut)}, "update:bob,cat:time [series#3 " + cutM + " -29]"},
			{[][]string{with(t, seriesSent(), cut)}, "update@29:bob,cat:time [29#5 29T10]"},
		}},
		{"a date whose alarms alone are its own, told before", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{plain, "update@29:bob,cat:title+time+description [29#4 29T10]"},
			{[][]string{seriesSent(), with(t, asSeries(t), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"})}, "nobody"},
			{moved, "update@29:bob,cat:title+time+description [29#5 29T12]"},
		}},
		{"a date moved, then seven deleted at once, then all back", nil, []step{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, "update@29:bob,cat:time [29#4 29T14]"},
			{[][]string{seriesSent(seven...)}, "update:bob,cat:time [series#5 " + m + " -15 -22 -29 -06 -13 -20 -27]"},
			{plain, "update:bob,cat:time [series#7 " + m + "]"},
			{deleted, "cancel@29:bob,cat [29#8 29T10]"},
		}},
		// X was deleted, and the email that brought it back did not leave: its row was
		// edited meanwhile, so pcb kept it, without guests (bareX).
		{"a kept date brought back again", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{[][]string{seriesSent(), dateSent(22)}, "update@22:bob,cat:title+time+description [22#4 22T12]"},
		}},
		{"a kept date brought back as served", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{[][]string{seriesSent(exdate(22)), served}, "nobody"},
			{[][]string{seriesSent(), served}, "update@22:bob,cat:title+time+description [22#4 22T12]"},
		}},
		{"a kept date sent with its guests, its EXDATE still there", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{[][]string{seriesSent(exdate(22)), dateSent(22)}, "update@22:bob,cat:title+time+description [22#4 22T12]"},
		}},
		{"a kept date dropped again", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{[][]string{seriesSent(exdate(22))}, "nobody"},
			{plain, "update@22:bob,cat:time [22#4 22T10]"},
		}},
		{"a kept date dropped, back on the rule", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{plain, "update@22:bob,cat:time [22#4 22T10]"},
		}},
		{"the series retitled beside a kept date", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{[][]string{with(t, seriesSent(exdate(22)), retitled), served}, "update:bob,cat:title [series#2 " + m + " -22 22#4 22T12]"},
		}},
		{"a guest added beside a kept date", []seed{seriesSeed(exdate(22)), bareX()}, []step{
			{[][]string{seriesSent(exdate(22), danSent), served}, "request:dan update@22:bob,cat:title+time+description [series#2 " + m + " -22 22#4 22T12] [22#4 22T12]"},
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
			if c.rows != nil {
				s.rows = nil
				for _, r := range c.rows {
					s.rows = append(s.rows, r.row(t))
				}
			}
			guests := map[string]*guestCalendar{}
			for _, name := range []string{"bob@x.test", "cat@x.test"} {
				ev, err := ical.MergeEvent(texts(s.group().Rows[0].Event.Parts))
				if err != nil {
					t.Fatal(err)
				}
				guests[name] = newGuestCalendar(ev)
				for _, out := range ical.Exdates(ev) {
					guests[name].dates[out] = &guestDate{seq: 3, cancelled: true}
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
				if len(s.rows) > 0 {
					for _, name := range slices.Sorted(maps.Keys(guests)) {
						if differs := guests[name].differs(s, name); differs != "" {
							t.Errorf("save %d: %s holds %s", i+1, name, differs)
						}
					}
				}
				for _, last := range p.LastTold {
					if last.UID != planUID || !last.Until.After(d.Now) {
						t.Errorf("save %d: keeps %+v, want something of this meeting until it is over", i+1, last)
					}
					if rid := last.RecurrenceID; rid == nil {
						d.ToldSeries = max(d.ToldSeries, last.Sequence)
					} else {
						d.LeastDates[*rid] = max(d.LeastDates[*rid], last.Sequence+1)
					}
				}
			}
		})
	}
}

// The row made for a date told of before starts at what its guests were told when
// nobody is told of it now: they hold no other number, and Proton's web app drops
// an answer to one.
func TestPlanInviteNewRowOfADateToldBefore(t *testing.T) {
	d := inviteDefaults(t)
	d.LeastDates = map[int64]int{*rid(29): 7}
	s := &stand{t: t, rows: []cache.StoredRow{seriesSeed().row(t)}}
	p, err := Plan(s.group(), parse(t, cal(seriesSent(), with(t, asSeries(t), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}))), d)
	if err != nil || p.Invite != nil {
		t.Fatalf("told %q, %v; want nobody", toldOf(p.Invite), err)
	}
	s.write(p, d)
	if got := s.holds(); !slices.Equal(got, []string{"series#2 15T10 COUNT=10 bob=3 cat=1", "29#6 29T10 bob=3 cat=1"}) {
		t.Errorf("Proton holds %q, want the date at 6, the last told", got)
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

// N6: a date moved to an earlier day keeps its number until its own place in the
// rule is over too, even when it is dropped once nobody is told of it.
func TestPlanInviteKeepsAPastDatesNumber(t *testing.T) {
	d := inviteDefaults(t)
	d.Now = time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	x := xSeed("SEQUENCE:5")
	x.id, x.rid = "row-y", rid(29)
	for k, v := range x.parts {
		x.parts[k] = strings.ReplaceAll(v, "RECURRENCE-ID;TZID=Europe/Paris:20261122", "RECURRENCE-ID;TZID=Europe/Paris:20261129")
	}
	p, err := Plan(group(t, seriesSeed(), x), parse(t, cal(seriesSent(exdate(29)))), d)
	if err != nil || p.Invite != nil {
		t.Fatalf("told %q, %v; want nobody: the date was on the 22nd", toldOf(p.Invite), err)
	}
	if len(p.LastTold) != 1 || *p.LastTold[0].RecurrenceID != *rid(29) || p.LastTold[0].Sequence != 5 || !p.LastTold[0].Until.Equal(time.Unix(*rid(29)+3600, 0)) {
		t.Errorf("kept %+v, want the 29th at 5 until its hour is over", p.LastTold)
	}
}

// A series without end keeps the number of a guest taken off it for a year.
func TestPlanInviteKeepsARemovedGuestsNumber(t *testing.T) {
	d := inviteDefaults(t)
	endless := map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY"}
	m := seriesSeed()
	for k, v := range m.parts {
		m.parts[k] = strings.ReplaceAll(v, ";COUNT=10", "")
	}
	noCat := map[string]string{catServed: ""}
	p, err := Plan(group(t, m, xSeed("SEQUENCE:5")), parse(t, cal(with(t, seriesSent(), merged(endless, noCat)), with(t, dateSent(22), noCat))), d)
	if err != nil || toldOf(p.Invite) != "cancel:cat" {
		t.Fatalf("told %q, %v; want cat alone", toldOf(p.Invite), err)
	}
	if len(p.LastTold) != 1 || p.LastTold[0].RecurrenceID != nil || p.LastTold[0].Sequence != 6 || !p.LastTold[0].Until.Equal(d.Now.AddDate(1, 0, 0)) {
		t.Errorf("kept %+v, want the series at 6 for a year", p.LastTold)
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
