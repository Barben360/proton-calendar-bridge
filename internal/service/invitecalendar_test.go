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
)

// guestCalendar is what one guest's calendar holds of a series, from its emails
// alone. It is strict: an email that changes, excludes or brings back a date must
// be no older than what the calendar holds of that date (RFC 5546 §2.1.5), and
// newer than its cancellation.
type guestCalendar struct {
	master ical.Component
	seq    int
	out    bool                 // a CANCEL of the whole was the last word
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
	if g.out {
		return ""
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
			g.seq, g.out = seq, true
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
			g.master, g.seq, g.out = next, seq, false
		}
	}
	return strings.Join(dropped, "; ")
}

// differs is where the calendar of the guest email is not what Proton holds, ""
// for nowhere: what the series and each date show, and the SEQUENCE of every row,
// as Proton's web app drops an answer to any other. A date Proton holds without
// guests is nobody's yet, and one who is not on the meeting holds nothing of it.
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
	if master.Name == "" || !has(master) {
		if g.out {
			return ""
		}
		return "the series, and is not on it"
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

// chainStep is a save of the series in runChain.
type chainStep struct {
	body [][]string // nil: the delete
	// want is toldOf, then vevents of each email, then those a save given up left to
	// reach, if any. After unwritten, the write of this save is given up; after
	// inDoubt, so is the save at its first email, whose outcome is not known; after
	// lastInDoubt it is written, and given up for its last email alone.
	want string
}

const (
	unwritten   = "given up: "
	inDoubt     = "in doubt: "
	lastInDoubt = "the last in doubt: "
)

// runChain plays saves in a row on the series rows (nil: seriesSeed), whose guests
// are bob and cat: each guest's calendar takes every email, and after each save
// holds what Proton does, or a save given up names its guest. The journal between
// two is as a run leaves it. arrives: whether the emails in doubt reached their
// guests.
func runChain(t *testing.T, rows []seed, steps []chainStep, arrives bool) {
	t.Helper()
	if rows == nil {
		rows = []seed{seriesSeed()}
	}
	s := &stand{t: t}
	for _, r := range rows {
		s.rows = append(s.rows, r.row(t))
	}
	guests := map[string]*guestCalendar{}
	for _, name := range []string{"bob@x.test", "cat@x.test"} {
		var evs []ical.Component
		for _, r := range s.group().Rows {
			ev, err := ical.MergeEvent(texts(r.Event.Parts))
			if err != nil {
				t.Fatal(err)
			}
			if _, date := ical.RecurrenceID(ev); !date || strings.Contains(string(ev.Bytes()), name) {
				evs = append(evs, ev)
			}
		}
		guests[name] = newGuestCalendar(evs...)
		for _, out := range ical.Exdates(evs[0]) {
			guests[name].dates[out] = &guestDate{seq: 3, cancelled: true}
		}
	}
	const calID = "cal"
	var log store.InviteLog
	d := inviteDefaults(t)
	for i, step := range steps {
		d.Now = d.Now.Add(time.Minute)
		d.setTold(log, calID, planUID, d.Now)
		want, fails := strings.CutPrefix(step.want, unwritten)
		want, doubt := strings.CutPrefix(want, inDoubt)
		want, late := strings.CutPrefix(want, lastInDoubt)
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
		for _, last := range p.LastTold {
			if last.UID != planUID || !last.Until.After(d.Now) {
				t.Errorf("save %d: keeps %+v, want something of this meeting until it is over", i+1, last)
			}
		}
		got := toldOf(p.Invite)
		run := &store.InviteRun{ID: fmt.Sprint("run-", i), CalendarID: calID, UID: planUID, Step: store.InviteStepTold, Started: d.Now, LastTold: slices.Clone(p.LastTold)}
		if p.Invite != nil {
			if run.Ends = p.Invite.Ends; !p.Invite.Delete {
				run.Body = p.Invite.Body.Bytes()
			}
			for i, g := range p.Invite.Groups {
				ics := email(t, g, d)
				got += " " + fmt.Sprint(vevents(t, ics))
				outcome := store.InviteOutcomeSent
				switch last := i == len(p.Invite.Groups)-1; {
				case doubt && i > 0:
					outcome = "" // never called
				case doubt, late && last:
					outcome = store.InviteOutcomeUnknown
				}
				run.Emails = append(run.Emails, store.InviteEmail{Kind: emailKinds[g.Kind], To: g.To, RecurrenceID: g.RecurrenceID, ICS: []byte(ics), Outcome: outcome})
				for _, ev := range g.Events {
					if seq, _ := sequence(ev); p.Invite.Delete {
						run.Sequence = max(run.Sequence, seq)
					}
				}
				for _, to := range g.To {
					if outcome == "" || outcome == store.InviteOutcomeUnknown && !arrives {
						continue
					}
					if guests[to] == nil {
						guests[to] = newGuestCalendar()
					}
					if dropped := guests[to].take(g.Kind == mail.KindCancel, g.Events); dropped != "" {
						t.Errorf("save %d: %s's calendar drops the email: %s", i+1, to, dropped)
					}
				}
			}
			for i := range run.LastTold {
				run.LastTold[i].Run = run.ID
			}
			keepCancelled(run, &log)
			log.Runs = append(log.Runs, *run)
		} else {
			run = nil
			log.LastTold = mergeTold(append(log.LastTold, p.LastTold...))
		}
		seen := func() eventSeen {
			if len(s.rows) == 0 {
				return eventSeen{gone: true}
			}
			return seenOf(s.group())
		}
		switch {
		case fails, doubt:
			s.apply(p.Invite.Before)
			recordGivenUp(&log, run.ID, seen(), d.Now)
		case late:
			s.write(p, d)
			log.Runs[len(log.Runs)-1].Step = store.InviteStepWritten
			recordGivenUp(&log, run.ID, seen(), d.Now)
		default:
			s.write(p, d)
			if run != nil {
				endRuns(&log, func(r store.InviteRun) bool { return r.ID == run.ID })
			}
			over := map[string]bool{}
			for i, r := range log.Runs {
				now, stays, strangers := reviewGivenUp(r, seen(), true, run)
				if log.Runs[i], over[r.ID] = now, !stays; len(strangers) > 0 {
					t.Errorf("save %d: nobody tells %v that they are out", i+1, strangers)
				}
			}
			endRuns(&log, func(r store.InviteRun) bool { return over[r.ID] })
		}
		var named []string
		for _, r := range log.Runs {
			for _, g := range r.Reached {
				named = append(named, g.Email)
			}
		}
		if len(named) > 0 {
			got += " left:" + strings.ReplaceAll(strings.Join(slices.Compact(slices.Sorted(slices.Values(named))), ","), "@x.test", "")
		}
		if got != want {
			t.Errorf("save %d: told\n%s\nwant\n%s", i+1, got, want)
		}
		for _, name := range slices.Sorted(maps.Keys(guests)) {
			differs := ""
			if len(s.rows) > 0 {
				differs = guests[name].differs(s, name)
			} else if !guests[name].out {
				differs = "a meeting that is gone"
			}
			if differs != "" && !slices.Contains(named, name) {
				t.Errorf("save %d: %s holds %s", i+1, name, differs)
			}
		}
	}
}

// Rulings R47 and R48: saves whose write is given up among others.
func TestPlanInviteAfterAGiveUp(t *testing.T) {
	retitled := map[string]string{"SUMMARY:Standup": summaryEdit}
	cut := map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY;UNTIL=20261206T090000Z"}
	hour := map[string]string{"DTSTART;TZID=Europe/Paris:20261129T120000": "DTSTART;TZID=Europe/Paris:20261129T140000", "DTEND;TZID=Europe/Paris:20261129T130000": "DTEND;TZID=Europe/Paris:20261129T150000"}
	later := map[string]string{"DTSTART;TZID=Europe/Paris:20261115T100000": "DTSTART;TZID=Europe/Paris:20261115T110000", "DTEND;TZID=Europe/Paris:20261115T110000": "DTEND;TZID=Europe/Paris:20261115T120000"}
	noCat := map[string]string{catServed: ""}
	alarm := map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}
	plain := [][]string{seriesSent()}
	titled := [][]string{with(t, seriesSent(), retitled)}
	shorter := [][]string{with(t, seriesSent(), cut)}
	moved := [][]string{seriesSent(), dateSent(29)}
	again := [][]string{seriesSent(), with(t, dateSent(29), hour)}
	deleted := [][]string{seriesSent(exdate(29))}
	without := [][]string{with(t, seriesSent(), noCat)}
	withDan := [][]string{seriesSent(danSent)}
	danForCat := [][]string{with(t, seriesSent(danSent), noCat)}
	withX := []seed{seriesSeed(), xSeed("SEQUENCE:5")}
	for _, c := range []struct {
		name  string
		rows  []seed
		steps []chainStep
	}{
		{"the series cut, then a guest off", nil, []chainStep{
			{shorter, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{without, "cancel:cat update:bob [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10]"},
			{withDan, "request:cat,dan [series#4 15T10 COUNT=10]"},
		}},
		{"the series cut, then a guest on", nil, []chainStep{
			{shorter, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{withDan, "update:bob,cat request:dan [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10]"},
			{titled, "cancel:dan update:bob,cat:title [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10]"},
		}},
		{"the series cut, then an alarm, then a date moved", nil, []chainStep{
			{shorter, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{[][]string{with(t, seriesSent(), alarm)}, "nobody left:bob,cat"},
			{moved, "update:bob,cat:title+time+description [series#4 15T10 COUNT=10 29#4 29T12]"},
			{again, "update@29:bob,cat:time [29#5 29T14]"},
		}},
		{"the series cut, then the same", nil, []chainStep{
			{shorter, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{shorter, "update:bob,cat:time [series#4 15T10 UNTIL=20261206T090000Z]"},
			{plain, "update:bob,cat:time [series#5 15T10 COUNT=10]"},
		}},
		{"the series cut, then deleted", nil, []chainStep{
			{shorter, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{nil, "cancel:bob,cat [series#4 15T10 COUNT=10]"},
			{withDan, "request:bob,cat,dan [series#5 15T10 COUNT=10]"},
		}},
		{"a guest on, then a title", nil, []chainStep{
			{withDan, unwritten + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{titled, "cancel:dan update:bob,cat:title [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
			{withDan, "update:bob,cat:title request:dan [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest on, then the same", nil, []chainStep{
			{withDan, unwritten + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{withDan, "update:bob,cat request:dan [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
			{titled, "cancel:dan update:bob,cat:title [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest on, then another off", nil, []chainStep{
			{withDan, unwritten + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{without, "cancel:cat,dan [series#3 15T10 COUNT=10]"},
			{withDan, "update:bob request:cat,dan [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest on, then deleted", nil, []chainStep{
			{withDan, unwritten + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{nil, "cancel:bob,cat,dan [series#3 15T10 COUNT=10]"},
		}},
		{"a guest off, then a title", nil, []chainStep{
			{without, unwritten + "cancel:cat [series#2 15T10 COUNT=10] left:cat"},
			{titled, "update:bob,cat:title [series#3 15T10 COUNT=10]"},
			{without, "cancel:cat update:bob:title [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest off, then the same, then another on", nil, []chainStep{
			{without, unwritten + "cancel:cat [series#2 15T10 COUNT=10] left:cat"},
			{without, "cancel:cat [series#3 15T10 COUNT=10]"},
			{danForCat, "update:bob request:dan [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest replaced, then the same", nil, []chainStep{
			{danForCat, unwritten + "cancel:cat request:dan [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10] left:cat,dan"},
			{danForCat, "cancel:cat update:bob request:dan [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
			{titled, "cancel:dan update:bob:title request:cat [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest replaced, then a date moved", nil, []chainStep{
			{danForCat, unwritten + "cancel:cat request:dan [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10] left:cat,dan"},
			{moved, "cancel:dan update:bob,cat:title+time+description [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10 29#3 29T12]"},
		}},
		{"a date moved, then moved again", nil, []chainStep{
			{moved, unwritten + "update@29:bob,cat:title+time+description [29#3 29T12] left:bob,cat"},
			{again, "update@29:bob,cat:title+time+description [29#4 29T14]"},
			{titled, "update:bob,cat:title [series#5 15T10 COUNT=10]"},
		}},
		{"a date deleted, then a title", nil, []chainStep{
			{deleted, unwritten + "cancel@29:bob,cat [29#3 29T10] left:bob,cat"},
			{titled, "update:bob,cat:title [series#4 15T10 COUNT=10]"},
			{deleted, "update:bob,cat:title [series#4 15T10 COUNT=10 -29]"},
		}},
		{"a date deleted, then a guest off", nil, []chainStep{
			{deleted, unwritten + "cancel@29:bob,cat [29#3 29T10] left:bob,cat"},
			{without, "cancel:cat update:bob [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10]"},
			{plain, "request:cat [series#4 15T10 COUNT=10]"},
		}},
		{"a date deleted, then the same, then back", nil, []chainStep{
			{deleted, unwritten + "cancel@29:bob,cat [29#3 29T10] left:bob,cat"},
			{deleted, "cancel@29:bob,cat [29#4 29T10]"},
			{plain, "update@29:bob,cat:time [29#5 29T10]"},
		}},
		{"three times, then a guest off", nil, []chainStep{
			{shorter, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{withDan, unwritten + "update:bob,cat request:dan [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10] left:bob,cat,dan"},
			{deleted, unwritten + "cancel:dan update:bob,cat:time [series#5 15T10 COUNT=10] [series#5 15T10 COUNT=10 -29] left:bob,cat"},
			{without, "cancel:cat update:bob [series#6 15T10 COUNT=10] [series#6 15T10 COUNT=10]"},
		}},
		{"a delete, then a title", nil, []chainStep{
			{nil, unwritten + "cancel:bob,cat [series#3 15T10 COUNT=10] left:bob,cat"},
			{titled, "update:bob,cat:title [series#4 15T10 COUNT=10]"},
			{nil, "cancel:bob,cat [series#5 15T10 COUNT=10]"},
		}},
		{"a delete, then a date deleted", nil, []chainStep{
			{nil, unwritten + "cancel:bob,cat [series#3 15T10 COUNT=10] left:bob,cat"},
			{deleted, "update:bob,cat:time [series#4 15T10 COUNT=10 -29]"},
			{without, "cancel:cat update@29:bob:time [series#4 15T10 COUNT=10] [29#6 29T10]"},
		}},
		{"a changed date deleted, then a guest on", withX, []chainStep{
			{plain, unwritten + "update@22:bob,cat:title+time+description [22#6 22T10] left:bob,cat"},
			{[][]string{seriesSent(danSent), dateSent(22)}, "update:bob,cat request:dan [series#2 15T10 COUNT=10 22#7 22T12] [series#2 15T10 COUNT=10 22#7 22T12]"},
			{plain, "cancel:dan update@22:bob,cat:title+time+description [series#8 15T10 COUNT=10] [22#8 22T10]"},
		}},
		{"all of it cut, then a changed date's title", withX, []chainStep{
			{[][]string{with(t, seriesSent(), cut), dateSent(22)}, unwritten + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z 22#5 22T12] left:bob,cat"},
			{[][]string{seriesSent(), with(t, dateSent(22), map[string]string{"SUMMARY:Standup moved": "SUMMARY:Moved"})}, "update:bob,cat:title [series#4 15T10 COUNT=10 22#6 22T12]"},
			{[][]string{seriesSent(), with(t, dateSent(22), map[string]string{"SUMMARY:Standup moved": "SUMMARY:Moved twice"})}, "update@22:bob,cat:title [22#6 22T12]"},
		}},
		{"a save that landed, then one given up, then a guest off and on", nil, []chainStep{
			{moved, "update@29:bob,cat:title+time+description [29#3 29T12]"},
			{again, unwritten + "update@29:bob,cat:time [29#4 29T14] left:bob,cat"},
			{without, "cancel:cat update@29:bob:title+time+description [series#5 15T10 COUNT=10] [29#5 29T10]"},
			{plain, "update:bob request:cat [series#6 15T10 COUNT=10] [series#6 15T10 COUNT=10]"},
		}},
		// The date the save given up told of is on neither the series stored nor the new one.
		{"a date deleted, back in a save given up, then a title", nil, []chainStep{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{plain, unwritten + "update@29:bob,cat:time [29#4 29T10] left:bob,cat"},
			{[][]string{with(t, seriesSent(exdate(29)), retitled)}, "update:bob,cat:title [series#5 15T10 COUNT=10 -29]"},
		}},
		{"a date deleted, back in a save given up, then the series moved", nil, []chainStep{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{plain, unwritten + "update@29:bob,cat:time [29#4 29T10] left:bob,cat"},
			{[][]string{with(t, seriesSent("EXDATE;TZID=Europe/Paris:20261129T110000"), later)}, "update:bob,cat:time [series#5 15T11 COUNT=10 -29]"},
		}},
		{"a date deleted, back in a save given up, then a guest off and on", nil, []chainStep{
			{deleted, "cancel@29:bob,cat [29#3 29T10]"},
			{plain, unwritten + "update@29:bob,cat:time [29#4 29T10] left:bob,cat"},
			{[][]string{with(t, seriesSent(exdate(29)), noCat)}, "cancel:cat update:bob [series#5 15T10 COUNT=10] [series#5 15T10 COUNT=10 -29]"},
			{deleted, "request:cat [series#5 15T10 COUNT=10 -29]"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) { runChain(t, c.rows, c.steps, true) })
	}
}

// The same with emails whose outcome is never known: whether they reached their
// guests or not, each ends with what Proton holds, or a CANCEL, or named, and no
// calendar drops an email.
func TestPlanInviteAfterADoubt(t *testing.T) {
	cut := map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY;UNTIL=20261206T090000Z"}
	noCat := map[string]string{catServed: ""}
	plain := [][]string{seriesSent()}
	titled := [][]string{with(t, seriesSent(), map[string]string{"SUMMARY:Standup": summaryEdit})}
	alarmed := [][]string{with(t, seriesSent(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"})}
	shorter := [][]string{with(t, seriesSent(), cut)}
	moved := [][]string{seriesSent(), dateSent(29)}
	without := [][]string{with(t, seriesSent(), noCat)}
	withDan := [][]string{seriesSent(danSent)}
	titledWithDan := [][]string{with(t, seriesSent(danSent), map[string]string{"SUMMARY:Standup": summaryEdit})}
	titledWithout := [][]string{with(t, seriesSent(), map[string]string{"SUMMARY:Standup": summaryEdit, catServed: ""})}
	for _, c := range []struct {
		name  string
		steps []chainStep
	}{
		{"the series cut, then a title", []chainStep{
			{shorter, inDoubt + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{titled, "update:bob,cat:title [series#4 15T10 COUNT=10]"},
		}},
		{"the series cut, then an alarm, then a guest off", []chainStep{
			{shorter, inDoubt + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{alarmed, "nobody left:bob,cat"},
			{without, "cancel:cat update:bob [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10]"},
		}},
		{"the series cut, then deleted", []chainStep{
			{shorter, inDoubt + "update:bob,cat:time [series#3 15T10 UNTIL=20261206T090000Z] left:bob,cat"},
			{nil, "cancel:bob,cat [series#4 15T10 COUNT=10]"},
		}},
		{"a date moved, then a title", []chainStep{
			{moved, inDoubt + "update@29:bob,cat:title+time+description [29#3 29T12] left:bob,cat"},
			{titled, "update:bob,cat:title [series#4 15T10 COUNT=10]"},
		}},
		{"a date moved, then an alarm, then a guest off", []chainStep{
			{moved, inDoubt + "update@29:bob,cat:title+time+description [29#3 29T12] left:bob,cat"},
			{alarmed, "nobody left:bob,cat"},
			{without, "cancel:cat update:bob [series#4 15T10 COUNT=10] [series#4 15T10 COUNT=10]"},
		}},
		{"a date moved, then deleted", []chainStep{
			{moved, inDoubt + "update@29:bob,cat:title+time+description [29#3 29T12] left:bob,cat"},
			{nil, "cancel:bob,cat [series#4 15T10 COUNT=10]"},
		}},
		{"a guest on, then a title", []chainStep{
			{withDan, inDoubt + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{titled, "cancel:dan update:bob,cat:title [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"a guest on, then an alarm, then another off", []chainStep{
			{withDan, inDoubt + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{alarmed, "nobody left:dan"},
			{without, "cancel:cat,dan [series#3 15T10 COUNT=10]"},
		}},
		{"a guest on, then deleted", []chainStep{
			{withDan, inDoubt + "request:dan [series#2 15T10 COUNT=10] left:dan"},
			{nil, "cancel:bob,cat,dan [series#3 15T10 COUNT=10]"},
		}},
		{"a guest off, then a title", []chainStep{
			{without, inDoubt + "cancel:cat [series#2 15T10 COUNT=10] left:cat"},
			{titled, "update:bob,cat:title [series#3 15T10 COUNT=10]"},
		}},
		{"a guest off, then an alarm, then off again", []chainStep{
			{without, inDoubt + "cancel:cat [series#2 15T10 COUNT=10] left:cat"},
			{alarmed, "nobody left:cat"},
			{without, "cancel:cat [series#3 15T10 COUNT=10]"},
		}},
		{"a guest off, then deleted", []chainStep{
			{without, inDoubt + "cancel:cat [series#2 15T10 COUNT=10] left:cat"},
			{nil, "cancel:bob,cat [series#3 15T10 COUNT=10]"},
		}},
		{"a guest off before the others are told, then the same, then as it was", []chainStep{
			{titledWithout, inDoubt + "cancel:cat update:bob:title [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10] left:cat"},
			{titledWithout, "cancel:cat update:bob:title [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
			{plain, "update:bob:title request:cat [series#3 15T10 COUNT=10] [series#3 15T10 COUNT=10]"},
		}},
		{"written, a guest on in doubt, then a guest off", []chainStep{
			{titledWithDan, lastInDoubt + "update:bob,cat:title request:dan [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10] left:dan"},
			{titledWithout, "cancel:cat,dan [series#2 15T10 COUNT=10]"},
		}},
		{"written, a guest on in doubt, then deleted", []chainStep{
			{titledWithDan, lastInDoubt + "update:bob,cat:title request:dan [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10] left:dan"},
			{nil, "cancel:bob,cat,dan [series#3 15T10 COUNT=10]"},
		}},
		{"written, the others in doubt, then a guest back", []chainStep{
			{titledWithout, lastInDoubt + "cancel:cat update:bob:title [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10] left:bob"},
			{plain, "update:bob:title request:cat [series#2 15T10 COUNT=10] [series#2 15T10 COUNT=10]"},
		}},
	} {
		for how, arrives := range map[string]bool{"arrived": true, "never left": false} {
			t.Run(c.name+"/"+how, func(t *testing.T) { runChain(t, nil, c.steps, arrives) })
		}
	}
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
