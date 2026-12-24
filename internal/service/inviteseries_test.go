package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The meeting of these tests is a weekly series of ten from 2026-11-15, 10:00
// Paris time, bob and cat its guests; X, its occurrence of the 22nd, was moved
// to 12:00 (exceptionParts).

func seriesSeed(lines ...string) seed {
	p := organisedParts(seriesParts("SEQUENCE:2"), bobStored, catStored)
	return seed{id: "row-m", parts: addingLines(p, lines...), attendees: guestStatuses, isOrganizer: new(1)}
}

func addingLines(p map[ical.PartKind]string, lines ...string) map[ical.PartKind]string {
	for _, l := range lines {
		p[ical.SharedSigned] = strings.Replace(p[ical.SharedSigned], "\r\nEND:VEVENT", "\r\n"+l+"\r\nEND:VEVENT", 1)
	}
	return p
}

// xSeed is X's row, of SEQUENCE seq; bob accepted the series and declined X.
func xSeed(seq string) seed {
	return seed{id: "row-x", rid: rid(22), parts: organisedParts(exceptionParts(22, seq), bobStored, catStored),
		attendees: strings.Replace(guestStatuses, `"Status":3`, `"Status":2`, 1), isOrganizer: new(1)}
}

// seriesSent and dateSent are what a calendar app sends back of them; dateSent
// is the date of day d moved to 12:00.
func seriesSent(lines ...string) []string {
	return append(append(seriesBody("SEQUENCE:2"), organizerLine, bobServed, catServed), lines...)
}

func dateSent(d int, lines ...string) []string {
	return append(append(exceptionBody(d, "SEQUENCE:2"), organizerLine, bobServed, catServed), lines...)
}

// asSeries is the date of the 29th as the series has it, alarms aside.
func asSeries(t *testing.T) []string {
	return with(t, dateSent(29), map[string]string{
		"DTSTART;TZID=Europe/Paris:20261129T120000": "DTSTART;TZID=Europe/Paris:20261129T100000",
		"DTEND;TZID=Europe/Paris:20261129T130000":   "DTEND;TZID=Europe/Paris:20261129T110000",
		"SUMMARY:Standup moved":                     "SUMMARY:Standup",
	}, "DESCRIPTION:Daily sync")
}

func exdate(d int) string { return fmt.Sprintf("EXDATE;TZID=Europe/Paris:202611%02dT100000", d) }

// toldOf is told with the day of the occurrence each email is about.
func toldOf(w *InviteWrite) string {
	list := strings.Split(told(w), " ")
	if w == nil {
		return list[0]
	}
	for i, g := range w.Groups {
		if g.RecurrenceID != nil {
			kind, rest, _ := strings.Cut(list[i], ":")
			list[i] = kind + "@" + time.Unix(*g.RecurrenceID, 0).In(paris).Format("02") + ":" + rest
		}
	}
	return strings.Join(list, " ")
}

// vevents describes each VEVENT of an iCalendar text: "series" or the day of
// its RECURRENCE-ID, its SEQUENCE, its start, its rule, the days it excludes.
func vevents(t *testing.T, text string) []string {
	t.Helper()
	cals, err := ical.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	day := func(at int64) string { return time.Unix(at, 0).In(paris).Format("02") }
	var out []string
	for _, it := range cals[0].Items {
		if it.Comp == nil || it.Comp.Name != "VEVENT" {
			continue
		}
		c := *it.Comp
		s := "series"
		if at, ok := ical.RecurrenceID(c); ok {
			s = day(at)
		}
		seq, _ := c.Get("SEQUENCE")
		start, _ := c.Get("DTSTART")
		s += "#" + seq.Value + " " + strings.TrimSuffix(strings.TrimPrefix(start.Value, "202611"), "0000")
		if r, ok := c.Get("RRULE"); ok {
			s += " " + strings.TrimPrefix(r.Value, "FREQ=WEEKLY;")
		}
		for _, at := range ical.Exdates(c) {
			s += " -" + day(at)
		}
		out = append(out, s)
	}
	return out
}

// stand is what Proton holds as pcb writes to it: its rows by ID.
type stand struct {
	t    *testing.T
	rows []cache.StoredRow
	made int
}

func (s *stand) group() Group { return groupOf(s.t, s.rows...) }

func (s *stand) index(id string) int {
	i := slices.IndexFunc(s.rows, func(r cache.StoredRow) bool { return r.ID == id })
	if i < 0 {
		s.t.Fatalf("an operation on %s, which Proton does not hold", id)
	}
	return i
}

// apply plays ops and returns each opened, a delete zero.
func (s *stand) apply(ops []events.Op) []opened {
	s.t.Helper()
	out := make([]opened, len(ops))
	for n, op := range ops {
		if op.Delete != nil {
			i := s.index(op.Delete.ID)
			s.rows = slices.Delete(slices.Clone(s.rows), i, i+1)
			continue
		}
		id, at := "", -1
		var old *cache.StoredRow
		if op.Update != nil {
			id = op.Update.ID
			at = s.index(id)
			old = &s.rows[at]
		} else {
			s.made++
			id = "new-" + strconv.Itoa(s.made)
		}
		out[n] = open(s.t, op, old)
		ev, err := ical.MergeEvent([][]byte{[]byte(out[n].parts[ical.SharedSigned])})
		if err != nil {
			s.t.Fatal(err)
		}
		sd := seed{id: id, parts: out[n].parts, attendees: out[n].field("Attendees"), notifications: out[n].field("Notifications"), isOrganizer: new(1)}
		if rid, ok := ical.RecurrenceID(ev); ok {
			sd.rid = &rid
		}
		if at < 0 {
			s.rows = append(slices.Clone(s.rows), sd.row(s.t))
		} else {
			s.rows = slices.Clone(s.rows)
			s.rows[at] = sd.row(s.t)
		}
	}
	return out
}

// write plays all that p writes, its guests told, and returns the operations
// that follow the emails.
func (s *stand) write(p WritePlan, d Defaults) []events.Op {
	s.t.Helper()
	if p.Invite == nil {
		s.apply(p.Ops)
		return p.Ops
	}
	if len(p.Ops) != 0 {
		s.t.Fatalf("a plan that tells guests has ops %s", describe(p))
	}
	for _, o := range s.apply(p.Invite.Before) {
		if a := o.field("Attendees"); a != "[]" || o.parts[ical.Attendees] != "" {
			s.t.Errorf("a row is written before the emails with the guests %s %q", a, o.parts[ical.Attendees])
		}
	}
	if p.Invite.Delete {
		w, err := PlanDelete(s.group())
		if err != nil {
			s.t.Fatal(err)
		}
		s.apply(w.Ops)
		return w.Ops
	}
	body, err := ical.ParseJournalled(p.Invite.Body.Bytes())
	if err != nil {
		s.t.Fatal(err)
	}
	w, err := PlanTold(s.group(), body, p.Invite.defaults(d))
	if err != nil {
		s.t.Fatalf("PlanTold: %v", err)
	}
	s.apply(w.Ops)
	if again, err := PlanTold(s.group(), body, p.Invite.defaults(d)); err != nil || len(again.Ops) != 0 {
		s.t.Errorf("written again once written: ops %s, %v; want none", describe(again), err)
	}
	return w.Ops
}

// holds describes the rows, master first, then by date: vevents and each
// guest's answer.
func (s *stand) holds() []string {
	s.t.Helper()
	tokens := map[string]string{"tokbob": "bob", "tokcat": "cat", danToken: "dan"}
	var out []string
	for _, r := range s.group().Rows {
		ev, err := ical.MergeEvent(texts(r.Event.Parts))
		if err != nil {
			s.t.Fatal(err)
		}
		line := vevents(s.t, string(calendarOf([]ical.Component{ev})))[0]
		var meta struct {
			Attendees []struct {
				Token  string
				Status int
			}
		}
		if err := json.Unmarshal(r.Raw, &meta); err != nil {
			s.t.Fatal(err)
		}
		status := map[string]int{}
		for _, a := range meta.Attendees {
			status[a.Token] = a.Status
		}
		for _, p := range ev.Props() {
			if p.Name != "ATTENDEE" {
				continue
			}
			token, _ := p.Param("X-PM-TOKEN")
			n, ok := status[token]
			if !ok {
				s.t.Errorf("%s: %s has no status", line, p.Value)
			}
			delete(status, token)
			line += " " + tokens[token] + "=" + strconv.Itoa(n)
		}
		if len(status) != 0 {
			s.t.Errorf("%s: the statuses %v are of nobody", line, status)
		}
		out = append(out, line)
	}
	slices.SortFunc(out, func(a, b string) int {
		if x, y := strings.HasPrefix(a, "series"), strings.HasPrefix(b, "series"); x != y {
			if x {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	return out
}

// seriesCase is a save of the series (body nil: its delete).
type seriesCase struct {
	name string
	now  time.Time // zero: testNow
	rows []seed
	body [][]string

	told   string     // toldOf
	emails [][]string // vevents of each email
	before int        // rows made before the emails
	ops    string     // after them
	holds  []string   // Proton, in the end
	// staleAgain: the same body once more is not what Proton holds: the app
	// left the guests of X as they were, which now differ from the series'.
	staleAgain bool
}

func seriesCases(t *testing.T) []seriesCase {
	withX := []seed{seriesSeed(), xSeed("SEQUENCE:2")}
	alone := []seed{seriesSeed()}
	hour := map[string]string{"DTSTART;TZID=Europe/Paris:20261122T120000": "DTSTART;TZID=Europe/Paris:20261122T140000", "DTEND;TZID=Europe/Paris:20261122T130000": "DTEND;TZID=Europe/Paris:20261122T150000"}
	alarm := map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}
	retitled := map[string]string{"SUMMARY:Standup": summaryEdit}
	noCat := map[string]string{catServed: ""}
	until := map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY;UNTIL=20261206T090000Z"}
	var allTen []string
	allDays := ""
	for i := range 10 {
		day := time.Date(2026, 11, 15+7*i, 10, 0, 0, 0, paris)
		allTen = append(allTen, "EXDATE;TZID=Europe/Paris:"+day.Format("20060102T150405"))
		allDays += " -" + day.Format("02")
	}
	const m, x = "series#2 15T10 COUNT=10", "22#2 22T12"
	const asked, askedX, reset = " bob=3 cat=1", " bob=2 cat=1", " bob=0 cat=0"
	return []seriesCase{
		// The plan's table.
		{name: "the series moved", rows: withX, body: [][]string{with(t, seriesSent(), at(15, 11)), dateSent(22)},
			told: "update:bob,cat:time", emails: [][]string{{"series#3 15T11 COUNT=10", "22#3 22T12"}},
			ops: "[update:row-m update:row-x]", holds: []string{"series#3 15T11 COUNT=10" + reset, "22#3 22T12" + askedX}},
		{name: "an occurrence moved", rows: withX, body: [][]string{seriesSent(), dateSent(22), dateSent(29)},
			told: "update@29:bob,cat:title+time+description", emails: [][]string{{"29#3 29T12"}}, before: 1,
			ops: "[update:new-1]", holds: []string{m + asked, x + askedX, "29#3 29T12" + reset}},
		{name: "a moved occurrence moved again", rows: withX, body: [][]string{seriesSent(), with(t, dateSent(22), hour)},
			told: "update@22:bob,cat:time", emails: [][]string{{"22#3 22T14"}},
			ops: "[update:row-x]", holds: []string{m + asked, "22#3 22T14" + reset}},
		{name: "a moved occurrence's alarms", rows: withX, body: [][]string{seriesSent(), with(t, dateSent(22), alarm)},
			told: "nobody", ops: "[update:row-x]", holds: []string{m + asked, x + askedX}},
		{name: "an occurrence deleted", rows: withX, body: [][]string{seriesSent(exdate(29)), dateSent(22)},
			told: "cancel@29:bob,cat", emails: [][]string{{"29#3 29T10"}},
			ops: "[update:row-m]", holds: []string{m + " -29" + asked, x + askedX}},
		{name: "a moved occurrence deleted", rows: []seed{seriesSeed(), xSeed("SEQUENCE:5")}, body: [][]string{seriesSent(exdate(22))},
			told: "cancel@22:bob,cat", emails: [][]string{{"22#6 22T12"}},
			ops: "[update:row-m delete:row-x]", holds: []string{m + " -22" + asked}},
		{name: "a past occurrence deleted", now: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), rows: withX, body: [][]string{seriesSent(exdate(15)), dateSent(22)},
			told: "nobody", ops: "[update:row-m]", holds: []string{m + " -15" + asked, x + askedX}},
		{name: "dan added", rows: withX, body: [][]string{seriesSent(danSent), dateSent(22)}, staleAgain: true,
			told: "request:dan", emails: [][]string{{m, x}},
			ops: "[update:row-m update:row-x]", holds: []string{m + asked + " dan=0", x + askedX + " dan=0"}},
		{name: "dan added, on the date too", rows: withX, body: [][]string{seriesSent(danSent), dateSent(22, danSent)},
			told: "request:dan", emails: [][]string{{m, x}},
			ops: "[update:row-m update:row-x]", holds: []string{m + asked + " dan=0", x + askedX + " dan=0"}},
		{name: "cat removed", rows: withX, body: [][]string{with(t, seriesSent(), noCat), dateSent(22)}, staleAgain: true,
			told: "cancel:cat", emails: [][]string{{m}},
			ops: "[update:row-m update:row-x]", holds: []string{m + " bob=3", x + " bob=2"}},
		{name: "the series cut", rows: withX, body: [][]string{with(t, seriesSent(), until), dateSent(22)},
			told: "update:bob,cat:time", emails: [][]string{{"series#3 15T10 UNTIL=20261206T090000Z", "22#3 22T12"}},
			ops: "[update:row-m update:row-x]", holds: []string{"series#3 15T10 UNTIL=20261206T090000Z" + reset, "22#3 22T12" + askedX}},
		{name: "the series deleted", rows: []seed{seriesSeed(), xSeed("SEQUENCE:5")},
			told: "cancel:bob,cat", emails: [][]string{{"series#6 15T10 COUNT=10"}},
			ops: "[delete:row-m delete:row-x]"},
		{name: "dan added and an occurrence moved", rows: withX, body: [][]string{seriesSent(danSent), dateSent(22, danSent), dateSent(29, danSent)},
			told: "request:dan update@29:bob,cat:title+time+description", emails: [][]string{{m, x, "29#3 29T12"}, {"29#3 29T12"}}, before: 1,
			ops: "[update:row-m update:row-x update:new-1]", holds: []string{m + asked + " dan=0", x + askedX + " dan=0", "29#3 29T12" + reset + " dan=0"}},

		// Nothing the guests see.
		{name: "sent back unchanged", rows: withX, body: [][]string{seriesSent(), dateSent(22)}, told: "nobody", ops: "[]", holds: []string{m + asked, x + askedX}},
		{name: "the series' alarms", rows: withX, body: [][]string{with(t, seriesSent(), alarm), dateSent(22)},
			told: "nobody", ops: "[update:row-m]", holds: []string{m + asked, x + askedX}},
		{name: "the series' TRANSP", rows: withX, body: [][]string{with(t, seriesSent(), map[string]string{"TRANSP:OPAQUE": "TRANSP:TRANSPARENT"}), dateSent(22)},
			told: "nobody", ops: "[update:row-m]", holds: []string{m + asked, x + askedX}},
		{name: "an occurrence's alarms", rows: alone, body: [][]string{seriesSent(), with(t, asSeries(t), alarm)},
			told: "nobody", ops: "[create]", holds: []string{m + asked, "29#2 29T10" + asked}},

		// One occurrence, the rest.
		{name: "an occurrence's title", rows: alone, body: [][]string{seriesSent(), with(t, asSeries(t), retitled)},
			told: "update@29:bob,cat:title", emails: [][]string{{"29#2 29T10"}}, before: 1,
			ops: "[update:new-1]", holds: []string{m + asked, "29#2 29T10" + asked}},
		{name: "a moved occurrence put back by the app", rows: withX, body: [][]string{seriesSent()},
			told: "update@22:bob,cat:title+time+description", emails: [][]string{{"22#3 22T10"}},
			ops: "[delete:row-x]", holds: []string{m + asked}},
		{name: "two occurrences deleted and one moved", rows: withX, body: [][]string{seriesSent(exdate(22), exdate(29)), with(t, dateSent(15), map[string]string{"SUMMARY:Standup moved": "SUMMARY:Standup"}, "DESCRIPTION:Daily sync")},
			told: "cancel@22:bob,cat cancel@29:bob,cat update@15:bob,cat:time", emails: [][]string{{"22#3 22T12"}, {"29#3 29T10"}, {"15#3 15T12"}}, before: 1,
			ops: "[update:row-m update:new-1 delete:row-x]", holds: []string{m + " -22 -29" + asked, "15#3 15T12" + reset}},

		// With the series: one email says it all to those who stay.
		{name: "a new title and an occurrence deleted", rows: withX, body: [][]string{with(t, seriesSent(exdate(29)), retitled), dateSent(22)},
			told: "update:bob,cat:title", emails: [][]string{{m + " -29", x}},
			ops: "[update:row-m]", holds: []string{m + " -29" + asked, x + askedX}},
		{name: "moved with its dates", rows: []seed{seriesSeed(), xSeed("SEQUENCE:5")},
			body: [][]string{with(t, seriesSent(), at(16, 10)), with(t, dateSent(22), map[string]string{"RECURRENCE-ID;TZID=Europe/Paris:20261122T100000": "RECURRENCE-ID;TZID=Europe/Paris:20261123T100000"})},
			told: "update:bob,cat:time", emails: [][]string{{"series#6 16T10 COUNT=10", "23#6 22T12"}}, before: 1,
			ops: "[update:row-m update:new-1 delete:row-x]", holds: []string{"series#6 16T10 COUNT=10" + reset, "23#6 22T12" + reset}},
		{name: "cat removed, dan added, two occurrences changed", rows: withX, body: [][]string{with(t, seriesSent(danSent, exdate(29)), noCat), with(t, dateSent(22, danSent), merged(noCat, hour))},
			told: "cancel:cat request:dan cancel@29:bob update@22:bob:time", emails: [][]string{{m}, {m + " -29", "22#3 22T14"}, {"29#3 29T10"}, {"22#3 22T14"}},
			ops: "[update:row-m update:row-x]", holds: []string{m + " -29 bob=3 dan=0", "22#3 22T14 bob=0 dan=0"}},

		// Over.
		{name: "a past occurrence moved within the past", now: time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC), rows: withX, body: [][]string{seriesSent(), with(t, dateSent(22), hour)},
			told: "nobody", ops: "[update:row-x]", holds: []string{m + asked, "22#3 22T14" + askedX}},
		{name: "a past occurrence moved to come", now: time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC), rows: withX,
			body: [][]string{seriesSent(), with(t, dateSent(22), map[string]string{"DTSTART;TZID=Europe/Paris:20261122T120000": "DTSTART;TZID=Europe/Paris:20261127T120000", "DTEND;TZID=Europe/Paris:20261122T130000": "DTEND;TZID=Europe/Paris:20261127T130000"})},
			told: "update@22:bob,cat:time", emails: [][]string{{"22#3 27T12"}},
			ops: "[update:row-x]", holds: []string{m + asked, "22#3 27T12" + reset}},
		{name: "the series over, an occurrence deleted", now: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC), rows: withX, body: [][]string{seriesSent(exdate(22))},
			told: "nobody", ops: "[update:row-m delete:row-x]", holds: []string{m + " -22" + asked}},
		{name: "a past occurrence brought back", now: time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC), rows: []seed{seriesSeed(exdate(15))}, body: [][]string{seriesSent()},
			told: "nobody", ops: "[update:row-m]", holds: []string{m + asked}},

		// Brought back (ruling R32).
		{name: "an occurrence brought back", rows: []seed{seriesSeed(exdate(29))}, body: [][]string{seriesSent()},
			told: "update@29:bob,cat:time", emails: [][]string{{"29#4 29T10"}},
			ops: "[update:row-m]", holds: []string{m + asked}},
		{name: "an occurrence brought back, moved", rows: []seed{seriesSeed(exdate(29))}, body: [][]string{seriesSent(), dateSent(29)},
			told: "update@29:bob,cat:title+time+description", emails: [][]string{{"29#4 29T12"}}, before: 1,
			ops: "[update:row-m update:new-1]", holds: []string{m + asked, "29#4 29T12" + reset}},
		{name: "dan added and an occurrence brought back", rows: []seed{seriesSeed(exdate(29))}, body: [][]string{seriesSent(danSent)},
			told: "request:dan update@29:bob,cat:time", emails: [][]string{{"series#4 15T10 COUNT=10"}, {"29#4 29T10"}},
			ops: "[update:row-m]", holds: []string{"series#4 15T10 COUNT=10" + asked + " dan=0"}},

		// An EXDATE by its day.
		{name: "an occurrence deleted by its day", rows: withX, body: [][]string{seriesSent("EXDATE;VALUE=DATE:20261129"), dateSent(22)},
			told: "cancel@29:bob,cat", emails: [][]string{{"29#3 29T10"}},
			ops: "[update:row-m]", holds: []string{m + " -29" + asked, x + askedX}},
		{name: "an occurrence deleted by its day brought back", rows: []seed{seriesSeed("EXDATE;VALUE=DATE:20261129")}, body: [][]string{seriesSent()},
			told: "update@29:bob,cat:time", emails: [][]string{{"29#4 29T10"}},
			ops: "[update:row-m]", holds: []string{m + asked}},
		{name: "the day of an EXDATE written as its time", rows: []seed{seriesSeed("EXDATE;VALUE=DATE:20261129")}, body: [][]string{seriesSent(exdate(29))},
			told: "nobody", ops: "[update:row-m]", holds: []string{m + " -29" + asked}},

		// Nothing left of it.
		{name: "a series with no occurrence left retitled", rows: []seed{seriesSeed(allTen...)}, body: [][]string{with(t, seriesSent(allTen...), retitled)},
			told: "nobody", ops: "[update:row-m]", holds: []string{m + allDays + asked}},
		{name: "a series with no occurrence left deleted", rows: []seed{seriesSeed(allTen...)}, told: "nobody", ops: "[delete:row-m]"},
		{name: "the last occurrence deleted", rows: []seed{seriesSeed(allTen[1:]...)}, body: [][]string{seriesSent(allTen...)},
			told: "cancel@15:bob,cat", emails: [][]string{{"15#3 15T10"}},
			ops: "[update:row-m]", holds: []string{m + allDays + asked}},

		// A new series.
		{name: "a new series with a moved occurrence", body: [][]string{append(seriesBody("SEQUENCE:0"), organizerLine, danSent), append(exceptionBody(22, "SEQUENCE:0"), organizerLine, danSent)},
			told: "request:dan", emails: [][]string{{"series#0 15T10 COUNT=10", "22#0 22T12"}}, before: 2,
			ops: "[update:new-1 update:new-2]", holds: []string{"series#0 15T10 COUNT=10 dan=0", "22#0 22T12 dan=0"}},
		{name: "a new series all past", now: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC), body: [][]string{append(seriesBody("SEQUENCE:0"), organizerLine, danSent), append(exceptionBody(22, "SEQUENCE:0"), organizerLine, danSent)},
			told: "nobody", ops: "[create create]", holds: []string{"series#0 15T10 COUNT=10 dan=0", "22#0 22T12 dan=0"}},
	}
}

// Design §7.2, the series rows, and rulings P6 and R30: whom each save of a
// series tells, of what, and what Proton holds before the emails and after.
func TestPlanInviteSeries(t *testing.T) {
	for _, c := range seriesCases(t) {
		t.Run(c.name, func(t *testing.T) {
			d := inviteDefaults(t)
			if !c.now.IsZero() {
				d.Now = c.now
			}
			s := &stand{t: t}
			for _, r := range c.rows {
				s.rows = append(s.rows, r.row(t))
			}
			var p WritePlan
			var err error
			if c.body == nil {
				p, err = PlanDeleteTelling(s.group(), d)
			} else {
				p, err = Plan(s.group(), parse(t, cal(c.body...)), d)
			}
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if got := toldOf(p.Invite); got != c.told {
				t.Fatalf("told %q, want %q", got, c.told)
			}
			if p.Invite != nil {
				var got [][]string
				for _, g := range p.Invite.Groups {
					got = append(got, vevents(t, email(t, g, d)))
				}
				if fmt.Sprint(got) != fmt.Sprint(c.emails) {
					t.Errorf("the emails hold\n%q\nwant\n%q", got, c.emails)
				}
				if got := len(p.Invite.Before); got != c.before {
					t.Errorf("%d operations before the emails, want %d", got, c.before)
				}
			}
			ops := s.write(p, d)
			if got := describe(WritePlan{Ops: ops}); got != c.ops {
				t.Errorf("ops %s, want %s", got, c.ops)
			}
			if got := s.holds(); !slices.Equal(got, c.holds) {
				t.Errorf("Proton holds\n%q\nwant\n%q", got, c.holds)
			}
			if c.body == nil {
				return
			}
			again, err := Plan(s.group(), parse(t, cal(c.body...)), d)
			if c.staleAgain {
				refusedWith(t, err, RefuseAttendeeChange)
			} else if err != nil || again.Invite != nil || len(again.Ops) != 0 {
				t.Errorf("the same body again: told %q, ops %s, %v; want nothing", toldOf(again.Invite), describe(again), err)
			}
		})
	}
}

// What is still refused: guests who differ on one occurrence, a date the rule
// never had, and a change of dates to come whose series is gone.
func TestPlanInviteSeriesRefused(t *testing.T) {
	noCat := map[string]string{catServed: ""}
	hour := map[string]string{"SUMMARY:Standup moved": "SUMMARY:Standup, later"}
	odd := xSeed("SEQUENCE:2")
	odd.parts = organisedParts(exceptionParts(22, "SEQUENCE:2"), bobStored, catStored, danStored())
	for name, c := range map[string]struct {
		rows []seed
		body [][]string
	}{
		"dan on a new date alone":               {[]seed{seriesSeed()}, [][]string{seriesSent(), dateSent(29, danSent)}},
		"dan on a stored date alone":            {[]seed{seriesSeed(), xSeed("SEQUENCE:2")}, [][]string{seriesSent(), dateSent(22, danSent)}},
		"cat off a stored date alone":           {[]seed{seriesSeed(), xSeed("SEQUENCE:2")}, [][]string{seriesSent(), with(t, dateSent(22), noCat)}},
		"cat off a new date alone":              {[]seed{seriesSeed()}, [][]string{seriesSent(), with(t, dateSent(29), noCat)}},
		"dan added, cat off a date":             {[]seed{seriesSeed(), xSeed("SEQUENCE:2")}, [][]string{seriesSent(danSent), with(t, dateSent(22, danSent), noCat)}},
		"a date without guests in a new series": {nil, [][]string{seriesSent(), exceptionBody(22, "SEQUENCE:2")}},
		"a date of other guests changed":        {[]seed{seriesSeed(), odd}, [][]string{seriesSent(), with(t, dateSent(22, danSent), hour)}},
		"a date the series does not have":       {[]seed{seriesSeed()}, [][]string{seriesSent(), dateSent(25)}},
		"one that an EXDATE named":              {[]seed{seriesSeed(exdate(25))}, [][]string{seriesSent(), dateSent(25)}},
		"a date whose series is gone":           {[]seed{xSeed("SEQUENCE:2")}, [][]string{with(t, dateSent(22), hour)}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &stand{t: t}
			g := Group{UID: planUID}
			for _, r := range c.rows {
				s.rows = append(s.rows, r.row(t))
				g = s.group()
			}
			_, err := Plan(g, parse(t, cal(c.body...)), inviteDefaults(t))
			refusedWith(t, err, RefuseAttendeeChange)
		})
	}
}

// bareX is X's row kept without its guests: pcb made it, its email did not
// leave, and somebody had edited it meanwhile.
func bareX() seed {
	return seed{id: "row-x", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:3"), attendees: "[]"}
}

// Ruling R33: its guests are the series', who know the occurrence as the series
// has it.
func TestPlanInviteDateWithoutGuests(t *testing.T) {
	const m, x = "series#2 15T10 COUNT=10", "22#3 22T12"
	const asked, reset = " bob=3 cat=1", " bob=0 cat=0"
	served := func(lines ...string) []string { return append(exceptionBody(22, "SEQUENCE:3"), lines...) }
	alarm := map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}
	retitled := map[string]string{"SUMMARY:Standup": summaryEdit}
	for _, c := range []struct {
		name   string
		body   [][]string // nil: the delete
		told   string
		emails [][]string
		ops    string
		holds  []string
	}{
		{"the same move again", [][]string{seriesSent(), dateSent(22)}, "update@22:bob,cat:title+time+description", [][]string{{"22#4 22T12"}},
			"[update:row-x]", []string{m + asked, "22#4 22T12" + reset}},
		{"its title, as served", [][]string{seriesSent(), with(t, served(), map[string]string{"SUMMARY:Standup moved": "SUMMARY:Later"})}, "update@22:bob,cat:title+time+description", [][]string{{x}},
			"[update:row-x]", []string{m + asked, x + reset}},
		{"the series retitled, it as served", [][]string{with(t, seriesSent(), retitled), served()}, "update:bob,cat:title", [][]string{{m, x}},
			"[update:row-m update:row-x]", []string{m + asked, x + reset}},
		{"dan added, it as served", [][]string{seriesSent(danSent), served()}, "request:dan update@22:bob,cat:title+time+description", [][]string{{m, x}, {x}},
			"[update:row-m update:row-x]", []string{m + asked + " dan=0", x + reset + " dan=0"}},
		{"dan added to both", [][]string{seriesSent(danSent), dateSent(22, danSent)}, "request:dan update@22:bob,cat:title+time+description", [][]string{{m, "22#4 22T12"}, {"22#4 22T12"}},
			"[update:row-m update:row-x]", []string{m + asked + " dan=0", "22#4 22T12" + reset + " dan=0"}},
		{"cat removed, it as served", [][]string{with(t, seriesSent(), map[string]string{catServed: ""}), served()}, "cancel:cat", [][]string{{"series#3 15T10 COUNT=10"}},
			"[update:row-m]", []string{"series#3 15T10 COUNT=10 bob=3", x}},
		{"deleted", [][]string{seriesSent(exdate(22))}, "cancel@22:bob,cat", [][]string{{"22#4 22T10"}},
			"[update:row-m delete:row-x]", []string{m + " -22" + asked}},
		{"put back on the rule", [][]string{seriesSent()}, "nobody", nil, "[delete:row-x]", []string{m + asked}},
		{"its alarms, as served", [][]string{seriesSent(), with(t, served(), alarm)}, "nobody", nil, "[update:row-x]", []string{m + asked, x}},
		{"the series' alarms", [][]string{with(t, seriesSent(), alarm), served()}, "nobody", nil, "[update:row-m]", []string{m + asked, x}},
		{"sent back as served", [][]string{seriesSent(), served()}, "nobody", nil, "[]", []string{m + asked, x}},
		{"the series deleted", nil, "cancel:bob,cat", [][]string{{"series#4 15T10 COUNT=10"}}, "[delete:row-m delete:row-x]", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := inviteDefaults(t)
			s := &stand{t: t, rows: []cache.StoredRow{seriesSeed().row(t), bareX().row(t)}}
			var p WritePlan
			var err error
			if c.body == nil {
				p, err = PlanDeleteTelling(s.group(), d)
			} else {
				p, err = Plan(s.group(), parse(t, cal(c.body...)), d)
			}
			if err != nil || toldOf(p.Invite) != c.told {
				t.Fatalf("told %q, %v; want %q", toldOf(p.Invite), err, c.told)
			}
			if p.Invite != nil {
				for i, g := range p.Invite.Groups {
					if got := vevents(t, email(t, g, d)); i >= len(c.emails) || !slices.Equal(got, c.emails[i]) {
						t.Errorf("email %d holds %q, want %q", i, got, c.emails)
					}
				}
			}
			if ops := s.write(p, d); describe(WritePlan{Ops: ops}) != c.ops {
				t.Errorf("ops %s, want %s", describe(WritePlan{Ops: ops}), c.ops)
			}
			if got := s.holds(); !slices.Equal(got, c.holds) {
				t.Errorf("Proton holds\n%q\nwant\n%q", got, c.holds)
			}
		})
	}
	t.Run("dan alone on it", func(t *testing.T) {
		_, err := Plan(group(t, seriesSeed(), bareX()), parse(t, cal(seriesSent(), served(organizerLine, danSent))), inviteDefaults(t))
		refusedWith(t, err, RefuseAttendeeChange)
	})
}

// The email about a whole series gives its EXDATEs in the type of its start,
// which RFC 5545 §3.8.5.1 asks and guests' calendars go by.
func TestPlanInviteSeriesExcludesByTime(t *testing.T) {
	d := inviteDefaults(t)
	body := with(t, seriesSent("EXDATE;VALUE=DATE:20261129"), map[string]string{"SUMMARY:Standup": summaryEdit})
	p, err := Plan(group(t, seriesSeed()), parse(t, cal(body)), d)
	if err != nil || toldOf(p.Invite) != "update:bob,cat:title" {
		t.Fatalf("told %q, %v", toldOf(p.Invite), err)
	}
	if got := linesOf(email(t, p.Invite.Groups[0], d), "EXDATE"); !slices.Equal(got, []string{exdate(29)}) {
		t.Errorf("the guests are told %q, want %q", got, exdate(29))
	}
}

// A date whose guests are not the series', as Proton holds it, stops nothing
// that tells nobody of it.
func TestPlanInviteDateOfOtherGuests(t *testing.T) {
	odd := xSeed("SEQUENCE:2")
	odd.parts = organisedParts(exceptionParts(22, "SEQUENCE:2"), bobStored, catStored, danStored())
	odd.attendees = "[" + bobStatus + "," + catStatus + "," + danStatus() + "]"
	alarm := map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}
	for name, c := range map[string]struct {
		body [][]string
		ops  string
		told string
	}{
		"sent back":           {[][]string{seriesSent(), dateSent(22, danSent)}, "[]", "nobody"},
		"its alarms":          {[][]string{seriesSent(), with(t, dateSent(22, danSent), alarm)}, "[update:row-x]", "nobody"},
		"the series' alarms":  {[][]string{with(t, seriesSent(), alarm), dateSent(22, danSent)}, "[update:row-m]", "nobody"},
		"it is deleted":       {[][]string{seriesSent(exdate(22))}, "[update:row-m delete:row-x]", "cancel@22:bob,cat,dan"},
		"another one deleted": {[][]string{seriesSent(exdate(29)), dateSent(22, danSent)}, "[update:row-m]", "cancel@29:bob,cat"},
	} {
		s := &stand{t: t, rows: []cache.StoredRow{seriesSeed().row(t), odd.row(t)}}
		d := inviteDefaults(t)
		p, err := Plan(s.group(), parse(t, cal(c.body...)), d)
		if err != nil || toldOf(p.Invite) != c.told {
			t.Errorf("%s: told %q, %v; want %q", name, toldOf(p.Invite), err, c.told)
			continue
		}
		if ops := s.write(p, d); describe(WritePlan{Ops: ops}) != c.ops {
			t.Errorf("%s: ops %s, want %s", name, describe(WritePlan{Ops: ops}), c.ops)
		}
	}
}

// The delete of dates whose series is gone: each to come is cancelled for its
// guests, and none keeps the others from going.
func TestPlanInviteDeleteDatesWithoutTheirSeries(t *testing.T) {
	at := func(n int) seed { // the nth week's, moved to 12:00, at SEQUENCE n
		day := time.Date(2026, 11, 15+7*n, 10, 0, 0, 0, paris)
		p := exceptionParts(22, "SEQUENCE:"+strconv.Itoa(n))
		for k := range p {
			p[k] = strings.ReplaceAll(p[k], "20261122", day.Format("20060102"))
		}
		at := day.Unix()
		return seed{id: "row-" + strconv.Itoa(n), rid: &at, parts: organisedParts(p, bobStored, catStored), attendees: guestStatuses, isOrganizer: new(1)}
	}
	seven := []seed{at(1), at(2), at(3), at(4), at(5), at(6), at(7)}
	alone := at(2)
	alone.parts, alone.attendees = exceptionParts(29, "SEQUENCE:2"), "[]"
	for _, c := range []struct {
		name   string
		now    time.Time
		rows   []seed
		told   string
		emails [][]string
		untold bool
	}{
		{"two to come", testNow, []seed{at(1), at(2)}, "cancel@22:bob,cat cancel@29:bob,cat", [][]string{{"22#2 22T12"}, {"29#3 29T12"}}, false},
		{"one over", time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC), []seed{at(1), at(2)}, "cancel@29:bob,cat", [][]string{{"29#3 29T12"}}, false},
		{"all over", time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC), []seed{at(1), at(2)}, "nobody", nil, false},
		{"one without guests", testNow, []seed{at(1), alone}, "cancel@22:bob,cat", [][]string{{"22#2 22T12"}}, false},
		{"six", testNow, seven[:6], "cancel@22:bob,cat cancel@29:bob,cat cancel@06:bob,cat cancel@13:bob,cat cancel@20:bob,cat cancel@27:bob,cat", nil, false},
		{"seven", testNow, seven, "nobody", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := inviteDefaults(t)
			d.Now = c.now
			s := &stand{t: t}
			for _, r := range c.rows {
				s.rows = append(s.rows, r.row(t))
			}
			p, err := PlanDeleteTelling(s.group(), d)
			if err != nil || toldOf(p.Invite) != c.told || (p.Untold != nil) != c.untold {
				t.Fatalf("told %q, %v, untold %+v; want %q", toldOf(p.Invite), err, p.Untold, c.told)
			}
			for i := range c.emails {
				if got := vevents(t, email(t, p.Invite.Groups[i], d)); !slices.Equal(got, c.emails[i]) {
					t.Errorf("email %d holds %q, want %q", i, got, c.emails[i])
				}
			}
			if ops := s.write(p, d); len(ops) != len(c.rows) || len(s.rows) != 0 {
				t.Errorf("ops %s, want every date deleted", describe(WritePlan{Ops: ops}))
			}
		})
	}
	t.Run("a cancellation known, and a date's", func(t *testing.T) {
		d := inviteDefaults(t)
		d.LeastSequence, d.LeastDates = 5, map[int64]int{*rid(29): 9}
		p, err := PlanDeleteTelling(group(t, at(1), at(2)), d)
		if err != nil || toldOf(p.Invite) != "cancel@22:bob,cat cancel@29:bob,cat" {
			t.Fatalf("told %q, %v", toldOf(p.Invite), err)
		}
		if a, b := vevents(t, email(t, p.Invite.Groups[0], d)), vevents(t, email(t, p.Invite.Groups[1], d)); a[0] != "22#5 22T12" || b[0] != "29#9 29T12" {
			t.Errorf("told %q and %q, want them at 5 and 9", a, b)
		}
	})
}

// Dates whose series is gone: what tells nobody is saved, the rest is not.
func TestPlanInviteDatesWithoutTheirSeries(t *testing.T) {
	g := group(t, xSeed("SEQUENCE:2"))
	p, err := Plan(g, parse(t, cal(with(t, dateSent(22), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"}))), inviteDefaults(t))
	if err != nil || p.Invite != nil || describe(p) != "[update:row-x]" {
		t.Errorf("its alarms: told %q, ops %s, %v; want it saved", toldOf(p.Invite), describe(p), err)
	}
	if p, err := Plan(g, parse(t, cal(dateSent(22))), inviteDefaults(t)); err != nil || len(p.Ops) != 0 {
		t.Errorf("sent back: ops %s, %v; want none", describe(p), err)
	}
	later := xSeed("SEQUENCE:2")
	later.id, later.rid, later.parts = "row-y", rid(29), organisedParts(exceptionParts(29, "SEQUENCE:2"), bobStored, catStored)
	two := group(t, xSeed("SEQUENCE:2"), later)
	between := inviteDefaults(t)
	between.Now = time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	title := map[string]string{"SUMMARY:Standup moved": "SUMMARY:Done"}
	for name, c := range map[string]struct {
		d    Defaults
		body [][]string
		want string // "": refused
	}{
		"the one over deleted":      {between, [][]string{dateSent(29)}, "[delete:row-x]"},
		"the one over changed":      {between, [][]string{with(t, dateSent(22), title), dateSent(29)}, "[update:row-x]"},
		"the one to come deleted":   {between, [][]string{dateSent(22)}, ""},
		"the one to come changed":   {between, [][]string{dateSent(22), with(t, dateSent(29), title)}, ""},
		"one deleted, both to come": {inviteDefaults(t), [][]string{dateSent(29)}, ""},
	} {
		p, err := Plan(two, parse(t, cal(c.body...)), c.d)
		if c.want == "" {
			refusedWith(t, err, RefuseAttendeeChange)
		} else if err != nil || p.Invite != nil || describe(p) != c.want {
			t.Errorf("%s: told %q, ops %s, %v; want %s", name, toldOf(p.Invite), describe(p), err, c.want)
		}
	}
}

// Beyond six emails, those who stay get one of the whole series instead.
func TestPlanInviteManyOccurrences(t *testing.T) {
	rows := []cache.StoredRow{seriesSeed().row(t)}
	days := []string{"20261115", "20261122", "20261129", "20261206", "20261213", "20261220", "20261227"}
	body := func(n int, lines ...string) string {
		var out []string
		for _, d := range days[:n] {
			out = append(out, "EXDATE;TZID=Europe/Paris:"+d+"T100000")
		}
		return cal(seriesSent(append(out, lines...)...))
	}
	for _, c := range []struct {
		n     int
		lines []string
		want  int
	}{{5, nil, 5}, {6, nil, 6}, {7, nil, 1}, {5, []string{danSent}, 6}, {6, []string{danSent}, 2}} {
		d := inviteDefaults(t)
		p, err := Plan(groupOf(t, rows...), parse(t, body(c.n, c.lines...)), d)
		if err != nil || p.Invite == nil || len(p.Invite.Groups) != c.want {
			t.Errorf("%d occurrences deleted, %d guests added: told %q, %v; want %d emails", c.n, len(c.lines), toldOf(p.Invite), err, c.want)
			continue
		}
		if first := p.Invite.Groups[0]; c.want <= 2 {
			if first.Kind != mail.KindUpdate || first.RecurrenceID != nil || !slices.Equal(first.Changed, []mail.Field{mail.FieldTime}) {
				t.Errorf("told %q, want an update of the series' time", toldOf(p.Invite))
			}
			if got := vevents(t, email(t, first, d)); len(got) != 1 || strings.Count(got[0], " -") != c.n {
				t.Errorf("the email holds %q, want the series without its %d occurrences", got, c.n)
			}
		}
		if p.Invite.Cancelled != nil {
			t.Error("several occurrences are cancelled, and one is written as the cancelled one")
		}
	}
}

// The Proton guests of a date the save adds get its key, all of them; those of
// an occurrence it cancels get the occurrence, signed, SEQUENCE and all.
func TestPlanInviteSeriesProtonGuests(t *testing.T) {
	d := inviteDefaults(t)
	guest := groupKeys(t).Own(meEmail)
	proton := func(names ...string) func(string) *crypto.KeyRing {
		return func(email string) *crypto.KeyRing {
			if slices.Contains(names, strings.TrimSuffix(email, "@x.test")) {
				return guest
			}
			return nil
		}
	}
	plan := func(body ...[]string) []events.Op {
		t.Helper()
		s := &stand{t: t, rows: []cache.StoredRow{seriesSeed().row(t), xSeed("SEQUENCE:2").row(t)}}
		p, err := Plan(s.group(), parse(t, cal(body...)), d)
		if err != nil || p.Invite == nil {
			t.Fatalf("told %q, %v", toldOf(p.Invite), err)
		}
		return s.write(p, d)
	}

	d.GuestKey = proton("bob", "cat")
	ops := plan(seriesSent(), dateSent(22), dateSent(29))
	var added []string
	for _, a := range ops[0].Update.Body.AddedProtonAttendees {
		added = append(added, a.Email)
	}
	if !slices.Equal(added, []string{"bob@x.test", "cat@x.test"}) {
		t.Errorf("a new date's AddedProtonAttendees are %q, want bob and cat", added)
	}

	d.GuestKey = proton("bob")
	for name, c := range map[string]struct {
		body [][]string
		want string
	}{
		"as the series has it": {[][]string{seriesSent(exdate(29)), dateSent(22)}, "29#3 29T10"},
		"moved before":         {[][]string{seriesSent(exdate(22))}, "22#3 22T12"},
	} {
		ops = plan(c.body...)
		parts := ops[0].Update.Body.CancelledOccurrenceContent
		if len(parts) != 1 || parts[0].Type != events.PartSigned || parts[0].Signature == "" {
			t.Fatalf("%s: CancelledOccurrenceContent = %+v, want one signed part", name, parts)
		}
		if got := vevents(t, parts[0].Data); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s: cancelled %q, want %q", name, got, c.want)
		}
		if strings.Contains(parts[0].Data, "SUMMARY") || strings.Contains(parts[0].Data, "ATTENDEE") {
			t.Errorf("%s: the cancelled occurrence shows its content in clear:\n%s", name, parts[0].Data)
		}
	}
	d.GuestKey = proton("nobody")
	if ops = plan(seriesSent(exdate(29)), dateSent(22)); ops[0].Update.Body.CancelledOccurrenceContent != nil {
		t.Error("an occurrence is cancelled for Proton guests, and there are none")
	}
}

// The rows a write deletes are those the save named: one of a date changed in
// Proton since stays, and one it deletes goes though somebody edited it.
func TestPlanToldDeletesWhatTheSaveNamed(t *testing.T) {
	d := inviteDefaults(t)
	stored := []cache.StoredRow{seriesSeed().row(t), xSeed("SEQUENCE:2").row(t)}
	p, err := Plan(groupOf(t, stored...), parse(t, cal(seriesSent(exdate(22)))), d)
	if err != nil || !slices.Equal(p.Invite.Deleted, []string{"row-x"}) {
		t.Fatalf("told %q, %v; want row-x deleted", toldOf(p.Invite), err)
	}
	edited := xSeed("SEQUENCE:7")
	other := seed{id: "row-y", rid: rid(29), parts: organisedParts(exceptionParts(29, "SEQUENCE:2"), bobStored, catStored), attendees: guestStatuses}
	w, err := PlanTold(groupOf(t, stored[0], edited.row(t), other.row(t)), p.Invite.Body, p.Invite.defaults(d))
	if err != nil || describe(w) != "[update:row-m delete:row-x]" {
		t.Errorf("ops %s, %v; want row-x deleted and row-y kept", describe(w), err)
	}
}

// An occurrence's answers go when it moves, but for one given since its guests
// were told, which is to the new time.
func TestPlanToldKeepsAnAnswerToAnOccurrence(t *testing.T) {
	d := inviteDefaults(t)
	stored := []cache.StoredRow{seriesSeed().row(t), xSeed("SEQUENCE:2").row(t)}
	body := with(t, dateSent(22), map[string]string{"DTSTART;TZID=Europe/Paris:20261122T120000": "DTSTART;TZID=Europe/Paris:20261122T113000"})
	p, err := Plan(groupOf(t, stored...), parse(t, cal(seriesSent(), body)), d)
	if err != nil || toldOf(p.Invite) != "update@22:bob,cat:time" {
		t.Fatalf("told %q, %v", toldOf(p.Invite), err)
	}
	// Cat, tentative on X, accepts; bob's stored "declined" is to the old time,
	// though he accepted the series.
	now := xSeed("SEQUENCE:2")
	now.attendees = strings.Replace(now.attendees, `"tokcat","Status":1`, `"tokcat","Status":3`, 1)
	s := &stand{t: t, rows: []cache.StoredRow{stored[0], now.row(t)}}
	s.write(p, d)
	if got := s.holds()[1]; !strings.HasSuffix(got, "bob=0 cat=3") {
		t.Errorf("Proton holds %q, want bob's answer gone and cat's kept", got)
	}
}

// A series stored without SEQUENCE gets one before a date is added to it.
func TestPlanInviteSeriesWithoutSequence(t *testing.T) {
	d := inviteDefaults(t)
	m := seriesSeed()
	m.parts[ical.SharedSigned] = strings.Replace(m.parts[ical.SharedSigned], "\r\nSEQUENCE:2", "", 1)
	m.notifications = `[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}]`
	s := &stand{t: t, rows: []cache.StoredRow{m.row(t)}}
	body := with(t, seriesSent(), map[string]string{"SEQUENCE:2": ""})
	p, err := Plan(s.group(), parse(t, cal(body, with(t, dateSent(29), map[string]string{"SEQUENCE:2": ""}))), d)
	if err != nil || p.Invite == nil {
		t.Fatalf("told %q, %v; want bob and cat told of the date", toldOf(p.Invite), err)
	}
	if describe(WritePlan{Ops: p.Invite.Before}) != "[update:row-m create]" {
		t.Fatalf("before the emails %s; want the series' SEQUENCE, then the date", describe(WritePlan{Ops: p.Invite.Before}))
	}
	first := open(t, p.Invite.Before[0], &s.rows[0])
	if got, want := first.parts[ical.SharedSigned], strings.Replace(m.parts[ical.SharedSigned], "\r\nEND:VEVENT", "\r\nSEQUENCE:0\r\nEND:VEVENT", 1); len(linesOf(got, "SEQUENCE")) != 1 || len(got) != len(want) {
		t.Errorf("the series is written as\n%s\nwant its SEQUENCE alone added", got)
	}
	if got := first.parts[ical.Attendees]; !slices.Equal(linesOf(got, "ATTENDEE"), []string{bobStored, catStored}) {
		t.Errorf("the series' guests are %q, want them kept", got)
	}
	if a, n := first.field("Attendees"), first.field("Notifications"); a != guestStatuses || n != m.notifications && !strings.Contains(n, "-PT1H") {
		t.Errorf("its answers are %s and its alarms %s, want both kept", a, n)
	}
}

// All-day series: a date is known by its day, and is over once that day is
// everywhere.
func TestPlanInviteAllDaySeries(t *testing.T) {
	day := func(s string) []string {
		return []string{"DTSTART;VALUE=DATE:202611" + s, "DTEND;VALUE=DATE:202611" + s[:1] + string(s[1]+1)}
	}
	allDay := map[string]string{startLine: day("15")[0], endLine: day("15")[1]}
	parts := organisedParts(seriesParts("SEQUENCE:2"), bobStored, catStored)
	parts[ical.SharedSigned] = strings.NewReplacer(startLine, allDay[startLine], endLine, allDay[endLine]).Replace(parts[ical.SharedSigned])
	m := seed{id: "row-m", fullDay: true, parts: parts, attendees: guestStatuses, isOrganizer: new(1)}
	body := with(t, seriesSent(), allDay)
	moved := with(t, dateSent(22), map[string]string{
		"RECURRENCE-ID;TZID=Europe/Paris:20261122T100000": "RECURRENCE-ID;VALUE=DATE:20261122",
		"DTSTART;TZID=Europe/Paris:20261122T120000":       day("23")[0], "DTEND;TZID=Europe/Paris:20261122T130000": day("23")[1]})
	for _, c := range []struct {
		name string
		now  time.Time
		body string
		told string
		want string
	}{
		{"moved a day", testNow, cal(body, moved), "update@22:bob,cat:title+time+description", "RECURRENCE-ID;VALUE=DATE:20261122"},
		{"deleted", testNow, cal(append(slices.Clone(body), "EXDATE;VALUE=DATE:20261122")), "cancel@22:bob,cat", "DTSTART;VALUE=DATE:20261122"},
		{"deleted while its day lasts somewhere", time.Date(2026, 11, 23, 11, 0, 0, 0, time.UTC), cal(append(slices.Clone(body), "EXDATE;VALUE=DATE:20261122")), "cancel@22:bob,cat", "DTEND;VALUE=DATE:20261123"},
		{"deleted once over", time.Date(2026, 11, 23, 13, 0, 0, 0, time.UTC), cal(append(slices.Clone(body), "EXDATE;VALUE=DATE:20261122")), "nobody", ""},
	} {
		d := inviteDefaults(t)
		d.Now = c.now
		p, err := Plan(group(t, m), parse(t, c.body), d)
		if err != nil || toldOf(p.Invite) != c.told {
			t.Errorf("%s: told %q, %v; want %q", c.name, toldOf(p.Invite), err, c.told)
			continue
		}
		if c.want != "" {
			if ics := email(t, p.Invite.Groups[0], d); !strings.Contains(ics, c.want+"\r\n") || strings.Contains(ics, "RRULE") {
				t.Errorf("%s: the email holds\n%s\nwant %s and no rule", c.name, ics, c.want)
			}
		}
	}
}

// A series keeps its wall clock across the change of clock, and so does what
// its guests are told of one occurrence after it.
func TestPlanInviteAcrossTheChangeOfClock(t *testing.T) {
	summer := strings.NewReplacer("20261115T", "20260920T")
	parts := organisedParts(seriesParts("SEQUENCE:2"), bobStored, catStored)
	parts[ical.SharedSigned] = summer.Replace(parts[ical.SharedSigned])
	m := seed{id: "row-m", parts: parts, attendees: guestStatuses, isOrganizer: new(1)}
	d := inviteDefaults(t)
	d.Now = time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	body := strings.Split(summer.Replace(strings.Join(seriesSent(), "\n")), "\n")
	// 1 November, 10:00 in Paris: 09:00 UTC, where September's were at 08:00.
	p, err := Plan(group(t, m), parse(t, cal(append(body, "EXDATE:20261101T090000Z"))), d)
	if err != nil || told(p.Invite) != "cancel:bob,cat" {
		t.Fatalf("told %q, %v; want the occurrence cancelled", told(p.Invite), err)
	}
	ics := email(t, p.Invite.Groups[0], d)
	for _, want := range []string{"RECURRENCE-ID;TZID=Europe/Paris:20261101T100000", "DTSTART;TZID=Europe/Paris:20261101T100000", "DTEND;TZID=Europe/Paris:20261101T110000"} {
		if !strings.Contains(ics, want+"\r\n") {
			t.Errorf("the email lacks %s:\n%s", want, ics)
		}
	}
}

// A guest who missed an email about one occurrence is told of the whole series
// by the next save that emails somebody, and not of its occurrence apart.
func TestPlanInviteSeriesTellsThoseNotTold(t *testing.T) {
	d := inviteDefaults(t)
	d.NotTold = []string{"bob@x.test"}
	g := group(t, seriesSeed(), xSeed("SEQUENCE:2"))
	p, err := Plan(g, parse(t, cal(seriesSent(exdate(29)), dateSent(22))), d)
	if err != nil || toldOf(p.Invite) != "update:bob cancel@29:cat" {
		t.Fatalf("told %q, %v; want bob of the series and cat of the occurrence", toldOf(p.Invite), err)
	}
	if got := vevents(t, email(t, p.Invite.Groups[0], d)); !slices.Equal(got, []string{"series#2 15T10 COUNT=10 -29", "22#2 22T12"}) {
		t.Errorf("bob is told %q, want the whole series", got)
	}
}

// A meeting made again under the UID of a cancelled one, without guests or by
// other means, is newer than the cancellation from its first email on.
func TestPlanInviteStoredMeetingIsNewerThanACancellation(t *testing.T) {
	bare := seed{id: "row-m", parts: seriesParts("SEQUENCE:2")}
	for _, c := range []struct {
		name   string
		rows   []seed
		body   [][]string
		told   string
		emails [][]string
		holds  []string
	}{
		{"dan its first guest", []seed{bare}, [][]string{append(seriesBody("SEQUENCE:2"), organizerLine, danSent)}, "request:dan",
			[][]string{{"series#9 15T10 COUNT=10"}}, []string{"series#9 15T10 COUNT=10 dan=0"}},
		{"with a changed date", []seed{seriesSeed(), xSeed("SEQUENCE:2")}, [][]string{seriesSent(danSent), dateSent(22, danSent)}, "request:dan",
			[][]string{{"series#9 15T10 COUNT=10", "22#9 22T12"}}, []string{"series#9 15T10 COUNT=10 bob=3 cat=1 dan=0", "22#9 22T12 bob=2 cat=1 dan=0"}},
		{"an occurrence deleted", []seed{seriesSeed()}, [][]string{seriesSent(exdate(29))}, "cancel@29:bob,cat",
			[][]string{{"29#9 29T10"}}, nil},
		{"deleted", []seed{seriesSeed()}, nil, "cancel:bob,cat", [][]string{{"series#9 15T10 COUNT=10"}}, nil},
		{"its alarms", []seed{seriesSeed()}, [][]string{with(t, seriesSent(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT5M"})}, "nobody", nil, []string{"series#2 15T10 COUNT=10 bob=3 cat=1"}},
	} {
		d := inviteDefaults(t)
		d.LeastSequence = 9
		s := &stand{t: t}
		for _, r := range c.rows {
			s.rows = append(s.rows, r.row(t))
		}
		var p WritePlan
		var err error
		if c.body == nil {
			p, err = PlanDeleteTelling(s.group(), d)
		} else {
			p, err = Plan(s.group(), parse(t, cal(c.body...)), d)
		}
		if err != nil || toldOf(p.Invite) != c.told {
			t.Errorf("%s: told %q, %v; want %q", c.name, toldOf(p.Invite), err, c.told)
			continue
		}
		var got [][]string
		if p.Invite != nil {
			for _, g := range p.Invite.Groups {
				got = append(got, vevents(t, email(t, g, d)))
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(c.emails) {
			t.Errorf("%s: the emails hold %q, want %q", c.name, got, c.emails)
		}
		if s.write(p, d); c.holds != nil && !slices.Equal(s.holds(), c.holds) {
			t.Errorf("%s: Proton holds %q, want %q", c.name, s.holds(), c.holds)
		}
	}
}

// Whom a save tells may hang on what Proton calls an address: the account
// itself under another spelling, or a guest of the series spelt otherwise on one
// date. The first plan asks; an ordinary meeting's asks nothing.
func TestPlanInviteAsksWhoIsWho(t *testing.T) {
	me := meEmail[:1] + "." + meEmail[1:]
	mine := "ATTENDEE;CN=Me;X-PM-TOKEN=tokme:mailto:" + me
	own := func(s seed, guests ...string) seed {
		s.parts[ical.Attendees] = frag(append([]string{"UID:" + planUID, stamp}, guests...)...)
		s.attendees = "[]"
		return s
	}
	served := "ATTENDEE;CN=Me:mailto:" + me
	alone := func(b []string) []string { return with(t, b, map[string]string{bobServed: served, catServed: ""}) }
	respelt := with(t, dateSent(29), map[string]string{bobServed: strings.Replace(bobServed, "bob@", "b.ob@", 1)})
	for _, c := range []struct {
		name  string
		rows  []seed
		body  [][]string
		undec bool
		told  string
	}{
		{"a title, the account its only attendee", []seed{own(seriesSeed(), mine)}, [][]string{with(t, alone(seriesSent()), map[string]string{"SUMMARY:Standup": summaryEdit})}, false, "nobody"},
		{"an occurrence, the account its only attendee", []seed{own(seriesSeed(), mine)}, [][]string{alone(seriesSent()), alone(dateSent(29))}, false, "nobody"},
		{"a delete, the account its only attendee", []seed{own(seriesSeed(), mine)}, nil, false, "nobody"},
		{"bob spelt otherwise on one date", []seed{seriesSeed()}, [][]string{seriesSent(), respelt}, true, "update@29:bob,cat:title+time+description"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var rows []cache.StoredRow
			for _, r := range c.rows {
				rows = append(rows, r.row(t))
			}
			plan := func(d Defaults) (WritePlan, error) {
				if c.body == nil {
					return PlanDeleteTelling(groupOf(t, rows...), d)
				}
				return Plan(groupOf(t, rows...), parse(t, cal(c.body...)), d)
			}
			d := inviteDefaults(t)
			first, err := plan(d)
			if err != nil || !slices.Contains(first.Unresolved, meEmail) || first.Undecided != c.undec {
				t.Fatalf("asks for %q, undecided %v, %v; want the account's addresses among them, undecided %v", first.Unresolved, first.Undecided, err, c.undec)
			}
			d.Canonical = func(email string) string {
				if !slices.Contains(first.Unresolved, email) {
					t.Errorf("%s was not asked for", email)
				}
				local, domain, _ := strings.Cut(email, "@")
				return strings.ReplaceAll(local, ".", "") + "@" + domain
			}
			p, err := plan(d)
			if err != nil || toldOf(p.Invite) != c.told || len(p.Unresolved) != 0 {
				t.Errorf("told %q, unresolved %q, %v; want %q", toldOf(p.Invite), p.Unresolved, err, c.told)
			}
		})
	}
	p, err := Plan(group(t, seriesSeed()), parse(t, cal(seriesSent(exdate(29)))), inviteDefaults(t))
	if err != nil || len(p.Unresolved) != 0 {
		t.Errorf("an ordinary save asks for %q, %v; want nothing", p.Unresolved, err)
	}
}
