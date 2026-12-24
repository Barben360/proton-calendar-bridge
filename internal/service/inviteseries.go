package service

// The planning of whom a save of a series tells of its occurrences (design
// 2026-12-20-invites §7.2, plan 2026-12-23 P6): one changed, moved or deleted,
// beside what planner.single says of the series itself. Like the rest of the
// planner, it does no I/O.

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// maxSaveEmails is the most emails one save sends (P6). A save that changes
// more occurrences than that tells those who stay of the whole series once.
const maxSaveEmails = 6

// errUndecided: whether a save is refused hangs on what Proton calls an address
// (WritePlan.Undecided).
var errUndecided = errors.New("planning a write: whether two addresses are one is unknown")

// seriesDate is one date of a series that a save changes, deletes, or keeps
// apart from the rule.
type seriesDate struct {
	rid int64
	row *row            // its exception row; nil: none
	was *ical.Component // as the guests know it; nil: the series had none there
	is  *ical.Component // as the save leaves it; nil: none
	// we is the changed date the save holds, its organizer, guests and SEQUENCE
	// set by planner.single; nil: the date follows the rule, or is no more.
	we     *ical.WriteEvent
	guests []guest // of we; else those who know it

	seq      int      // of its email, and of we
	changed  []string // visibleChanges from was to is
	moved    bool
	asks     bool // its guests answer again: it moved, or is new with a series that did
	over     bool // before and after: nobody is told of it
	ends     time.Time
	until    time.Time // when nothing can be said of it any more: ends, or the end of its place in the rule
	excluded bool      // by an EXDATE the save adds
	restored bool      // on the rule, excluded as stored and no more: an occurrence brought back
	differs  bool      // its guests are not the series', in Proton already

	// bare: its row has no guest, in a series that has some, whose guests it then
	// counts as having (ruling R33). pcb leaves such a row when somebody edited the
	// one it made for an email that did not leave. Nobody makes one on purpose:
	// Proton's web app changes guests on the whole series only. unsaid: the save
	// sends it without guests, as it was served; strayed is then what differs from
	// what those guests know, the series', and astray that its time does.
	bare, unsaid, astray bool
	strayed              []string
	// again: it is unsaid on a date the series excludes, as stored and as saved:
	// those guests have it cancelled until an email gives it to them (give).
	again bool
}

// told reports whether o's guests have something to be told.
func (o *seriesDate) told() bool {
	return !o.over && (o.was != nil && (o.is == nil || len(o.changed) > 0) || o.restored)
}

// give makes o, sent without its guests (unsaid), say all that they do not know
// of it, that it takes place again included.
func (o *seriesDate) give() {
	if o.changed = o.strayed; o.again {
		o.restored, o.moved, o.changed = true, o.astray, takesPlace(o.strayed)
	}
}

// takesPlace is changed, what an email about an occurrence brought back says
// changed: that it takes place, whatever else did.
func takesPlace(changed []string) []string {
	if slices.Contains(changed, "DTSTART") {
		return changed
	}
	return append(slices.Clone(changed), "DTSTART")
}

// appears reports whether the save makes an occurrence where the series never
// had one: a date off the rule.
func (o *seriesDate) appears() bool { return !o.over && o.was == nil && o.is != nil && !o.restored }

// occurrences are those the save of c, the series as prepared, with the changed
// dates of in, touches or keeps apart, by date: master and exceptions are the
// rows. Their guests and SEQUENCE are not set yet.
func (pl *planner) occurrences(master *row, exceptions map[int64]*row, in ical.Incoming, c ical.Component) ([]*seriesDate, error) {
	dates := map[int64]*seriesDate{}
	at := func(rid int64) *seriesDate {
		if dates[rid] == nil {
			dates[rid] = &seriesDate{rid: rid, row: exceptions[rid]}
		}
		return dates[rid]
	}
	for rid := range exceptions {
		at(rid)
	}
	for rid, we := range in.Exceptions {
		comp, err := pl.prepared(we)
		if err != nil {
			return nil, err
		}
		we.Comp = comp
		at(rid).we = &we
	}
	c = ical.TimedExdates(c)
	var series ical.Component // as stored
	if master != nil {
		series = ical.TimedExdates(master.stored)
		for _, rid := range ical.Exdates(c) {
			if _, kept := in.Exceptions[rid]; !kept && !ical.Excludes(series, rid) {
				at(rid).excluded = true
			}
		}
		for _, rid := range ical.Exdates(series) {
			if !ical.Excludes(c, rid) {
				at(rid)
			}
		}
	}
	out := make([]*seriesDate, 0, len(dates))
	for _, rid := range sortedKeys(dates) {
		o := dates[rid]
		if o.we != nil {
			o.is = &o.we.Comp
		} else if ev, ok := ical.OccurrenceAt(c, rid); ok {
			o.is = &ev
		}
		var rule *ical.Component // as the series has it, deleted or not
		if master != nil {
			if ev, ok := ical.OccurrenceAt(ical.WithoutExdates(series), rid); ok {
				rule = &ev
			}
		}
		excluded := rule != nil && ical.Excludes(series, rid)
		o.restored = o.row == nil && excluded && o.is != nil
		if o.row != nil {
			o.was = &o.row.stored
			o.bare = master != nil && !pl.hasGuest(o.row.stored) && pl.hasGuest(master.stored)
			o.unsaid = o.bare && o.we != nil && !pl.hasGuest(o.we.Comp)
			if o.bare && !o.unsaid && rule != nil && !excluded { // what its guests know of it
				o.was = rule
			}
			if o.unsaid && rule != nil {
				o.strayed, o.astray = changesOf(*rule, *o.is)
			}
			if o.bare && excluded { // they have it cancelled
				if o.unsaid && ical.Excludes(c, rid) {
					changed, _ := changesOf(o.row.stored, *o.is)
					o.again = len(changed) == 0
				}
				if !o.again {
					o.was, o.restored = nil, o.is != nil
				}
			}
		} else if !excluded {
			o.was = rule
		}
		switch {
		case o.restored:
			o.changed, o.moved = changesOf(*rule, *o.is)
			o.changed = takesPlace(o.changed)
		case o.was != nil && o.is != nil:
			o.changed, o.moved = changesOf(*o.was, *o.is)
		}
		o.over = true
		for _, ev := range []*ical.Component{o.was, o.is} {
			if ev == nil {
				continue
			}
			ends, over := pl.dateOver(*ev)
			o.over = o.over && over
			if ends.After(o.ends) {
				o.ends = ends
			}
		}
		// Its SEQUENCE may be needed as long as the series has it at its own time.
		if o.until = o.ends; rule != nil {
			if ends, _ := pl.dateOver(*rule); ends.After(o.until) {
				o.until = ends
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// seriesOver is over for the series master and its changed dates, each read by
// its own days or hours. One whose every occurrence was deleted is over since
// always; lastEnd says of it what it says of a series without end.
func (pl *planner) seriesOver(master ical.Component, dates []ical.Component) (time.Time, bool) {
	ends, _ := pl.over(lastEnd(master, dates, time.UTC), master)
	if ends.IsZero() {
		if occ, _, err := ical.Expand(master, dates, beginning, farFuture, time.UTC, 1); err == nil && len(occ) == 0 {
			return time.Unix(0, 0), true
		}
		return ends, false
	}
	for _, c := range dates {
		if last, _ := pl.dateOver(c); last.After(ends) {
			ends = last
		}
	}
	return ends, !ends.After(pl.d.Now)
}

// storedDates are the events of the exception rows, by date.
func storedDates(exceptions map[int64]*row) []ical.Component {
	var out []ical.Component
	for _, rid := range sortedKeys(exceptions) {
		out = append(out, exceptions[rid].stored)
	}
	return out
}

// keptDates are the changed dates the save keeps, by date.
func keptDates(list []*seriesDate) []ical.Component {
	var out []ical.Component
	for _, o := range list {
		if o.we != nil {
			out = append(out, o.we.Comp)
		}
	}
	return out
}

// tellsBare makes the dates of list sent without their guests (seriesDate.unsaid)
// say all that those guests do not know of them, when the save gives them the
// date: something of it changes, or an email about the whole series, to the guests
// invited or to one of known who missed the last, holds it. The others would have
// it in Proton at a time nobody told them. gone reports that the save tells guests
// they are out.
func (pl *planner) tellsBare(list []*seriesDate, known, invited []guest, gone bool) {
	tells := gone || len(invited) > 0 || slices.ContainsFunc(list, (*seriesDate).told)
	var apart []*seriesDate
	for _, o := range list {
		if o.told() {
			apart = append(apart, o)
		}
	}
	// Whether an email of the series goes.
	series := len(invited) > 0 || tells && slices.ContainsFunc(known, func(g guest) bool { return pl.behind(g, apart) })
	for _, o := range list {
		if o.unsaid && !o.restored && (series || len(o.changed) > 0) {
			o.give()
		}
	}
}

// dateGuests sets the guests of o, an occurrence of a series whose guests go
// from stored to guests. The change of the series' is every date's: an app may
// send a date with the guests it had, or with the new ones. Anything else is
// refused, as Proton changes guests on the whole series only; but a date whose
// guests differ in Proton already, sent back so, stays as it is, and one that has
// none there counts as having the series' (seriesDate.bare).
func (pl *planner) dateGuests(o *seriesDate, master *row, stored, guests, removed []guest) error {
	was := stored // who knows o
	if o.row != nil && !o.bare {
		was = pl.guestsOf(o.row.stored)
	}
	switch {
	case o.unsaid:
		o.guests = guests
		return nil
	case o.we != nil:
	case o.is != nil: // it follows the series again
		o.guests = guests
		return nil
	default:
		o.guests = slices.DeleteFunc(slices.Clone(was), func(g guest) bool { return slices.ContainsFunc(removed, g.is) })
		return nil
	}
	sent, same := pl.guestsOf(o.we.Comp), pl.sameGuests
	mayBe := func(b []guest) bool { return !same(sent, b) && looselySame(sent, b) }
	switch {
	case same(was, stored) && (same(sent, guests) || master != nil && same(sent, stored)):
	case same(sent, was) && same(stored, guests):
		o.guests, o.differs = was, true
		return nil
	case pl.d.Canonical == nil && (mayBe(guests) || mayBe(stored) || mayBe(was)):
		return errUndecided
	default:
		return refused(RefuseAttendeeChange, reasonDateGuests)
	}
	if o.row == nil {
		o.guests = guests
		return nil
	}
	// Each guest keeps the line of the date's own row. The account's own line
	// is no guest: the date has it when its row does and the app sent it.
	for _, g := range guests {
		if i := slices.IndexFunc(was, g.is); i >= 0 {
			g = was[i]
		} else if pl.self(g.email) {
			continue
		} else {
			g.added = true
		}
		o.guests = append(o.guests, g)
	}
	for _, g := range was {
		if pl.self(g.email) && !slices.ContainsFunc(o.guests, g.is) && slices.ContainsFunc(sent, g.is) {
			o.guests = append(o.guests, g)
		}
	}
	return nil
}

// sameGuests reports whether a and b are the same guests, the account aside.
func (pl *planner) sameGuests(a, b []guest) bool {
	in := func(a, b []guest) bool {
		return !slices.ContainsFunc(a, func(g guest) bool {
			return !pl.self(g.email) && !slices.ContainsFunc(b, func(o guest) bool { return g.is(o) || strings.EqualFold(g.email, o.email) })
		})
	}
	return in(a, b) && in(b, a)
}

// looseName is email's local part without what an address may be spelt with or
// without at one provider or another (dots, dashes, a "+" suffix, case). Two
// spellings of one address have one; two addresses may too, and Proton tells.
func looseName(email string) string {
	if at := strings.LastIndexByte(email, '@'); at >= 0 {
		email = email[:at]
	}
	email, _, _ = strings.Cut(email, "+")
	return strings.ToLower(strings.NewReplacer(".", "", "-", "", "_", "").Replace(email))
}

// looselySame reports whether a and b might be the same guests, were the
// spellings of their addresses known.
func looselySame(a, b []guest) bool {
	in := func(a, b []guest) bool {
		return !slices.ContainsFunc(a, func(g guest) bool {
			return !slices.ContainsFunc(b, func(o guest) bool { return looseName(g.email) == looseName(o.email) })
		})
	}
	return in(a, b) && in(b, a)
}

// maybeSelf reports whether an attendee of evs may be the account under another
// spelling: Proton was not asked, and a meeting whose only attendee is the
// account has no guests.
func (pl *planner) maybeSelf(evs []ical.Component) bool {
	if pl.d.Canonical != nil {
		return false
	}
	return slices.ContainsFunc(evs, func(c ical.Component) bool {
		return slices.ContainsFunc(pl.guestsOf(c), func(g guest) bool {
			return !pl.self(g.email) && slices.ContainsFunc(pl.d.Addresses, func(own string) bool { return looseName(own) == looseName(g.email) })
		})
	})
}

// unresolved are the addresses whose canonical form a plan may hang on: those of
// lists, then every attendee's of evs, then the account's own, in lower case,
// each once.
func (pl *planner) unresolved(evs []ical.Component, lists ...[]guest) []string {
	for _, c := range evs {
		lists = append(lists, pl.guestsOf(c))
	}
	var out []string
	for _, email := range slices.Concat(addresses(slices.Concat(lists...)), pl.d.Addresses) {
		if email = strings.ToLower(email); !slices.Contains(out, email) {
			out = append(out, email)
		}
	}
	return out
}

// eventsAt are the events of rows and of in (nil: none).
func eventsAt(rows []*row, in *ical.Incoming) []ical.Component {
	var out []ical.Component
	for _, r := range rows {
		out = append(out, r.stored)
	}
	if in == nil {
		return out
	}
	if in.Master != nil {
		out = append(out, in.Master.Comp)
	}
	for _, rid := range sortedKeys(in.Exceptions) {
		out = append(out, in.Exceptions[rid].Comp)
	}
	return out
}

// datesAlone plans a save of changed dates whose series is gone: what no guest
// would notice, and whatever is done to a date that is over. The rest is refused:
// a REQUEST about them would have no meeting to belong to. They can be deleted all
// together (deleteDates).
func (pl *planner) datesAlone(rows []*row, exceptions map[int64]*row, in ical.Incoming) (WritePlan, error) {
	in = pl.withoutSelf(nil, exceptions, in)
	other := refused(RefuseAttendeeChange, reasonOneOccurrence)
	if in.Master != nil {
		return WritePlan{}, other
	}
	for rid := range in.Exceptions {
		if exceptions[rid] == nil {
			return WritePlan{}, other
		}
	}
	for rid, r := range exceptions {
		_, over := pl.dateOver(r.stored)
		we, kept := in.Exceptions[rid]
		if !kept {
			if !over {
				return WritePlan{}, other
			}
			continue
		}
		c, err := pl.prepared(we)
		if err != nil {
			return WritePlan{}, err
		}
		if _, still := pl.dateOver(c); over && still {
			continue
		}
		if changed, _ := visibleChanges(r, c); len(changed) > 0 {
			return WritePlan{}, other
		}
	}
	return pl.mirror(rows, in)
}

// deleteDates is p, the delete of changed dates whose series is gone, telling the
// guests of each that is to come of its cancellation. Past maxSaveEmails nobody is
// told: no one email could say it all.
func (pl *planner) deleteDates(p WritePlan, rows []*row, exceptions map[int64]*row) (WritePlan, error) {
	out := &InviteWrite{Delete: true}
	for _, rid := range sortedKeys(exceptions) {
		r := exceptions[rid]
		ends, over := pl.dateOver(r.stored)
		guests := pl.storedGuests(r)
		to := pl.emailed(guests)
		if over || len(to) == 0 {
			continue
		}
		organizer, err := pl.organizer()
		if err != nil {
			return WritePlan{}, err
		}
		seq, _ := sequence(r.stored)
		seq = max(seq+1, pl.d.LeastSequence, pl.d.LeastDates[rid], pl.d.AboveSeries, pl.d.AboveDates[rid])
		out.Groups = append(out.Groups, InviteGroup{Kind: mail.KindCancel, To: addresses(to), RecurrenceID: new(rid), Ends: ends,
			Events: []ical.Component{meetingOf(r.stored, organizer, guests, seq)}})
		if ends.After(out.Ends) {
			out.Ends = ends
		}
	}
	switch n := len(out.Groups); {
	case n == 0:
		return p, nil
	case n > maxSaveEmails:
		p.Untold = &UntoldMeeting{Title: titleOf(out.Groups[0].Events[0]), TooMany: true}
		return p, nil
	}
	told := WritePlan{Invite: out}
	if evs := eventsAt(rows, nil); pl.maybeSelf(evs) {
		told.Unresolved = pl.unresolved(evs)
	}
	return told, nil
}

// dateOver is over for c, one occurrence.
func (pl *planner) dateOver(c ical.Component) (time.Time, bool) {
	return pl.over(lastEnd(ical.Component{}, []ical.Component{c}, time.UTC), c)
}

// dateSequence sets o's SEQUENCE: that of its row, or of the series as stored
// (own), one more when it moves or is deleted, and never under least, the
// series' new one (Proton refuses a lower one). What is told of it is newer than
// what its guests were last told (planner.dateFloor), and than a cancellation of
// the whole meeting; a row made for it while they are told nothing is as new as
// that: they hold no other number. said: an email of the series goes, which says it
// above what a save given up told of it.
func (pl *planner) dateSequence(o *seriesDate, own, least int, fresh, said bool) {
	switch {
	case o.told():
		least = max(least, pl.d.LeastSequence, pl.dateFloor(o, own))
	case o.row == nil:
		least = max(least, pl.d.LeastDates[o.rid]-1)
	}
	if said && !o.over {
		least = max(least, pl.d.AboveDates[o.rid])
	}
	switch {
	case o.row != nil:
		own, _ = sequence(o.row.stored)
	case fresh:
		own, _ = sequence(*o.is)
	}
	if o.moved || o.is == nil {
		own++
	}
	o.seq = max(own, least)
}

// dateFloor is the lowest SEQUENCE of what is next said of o: above the last one
// its guests were told, when the journal knows it (Defaults.LeastDates, and what
// the saves given up told). An occurrence brought back may have been cancelled
// without the journal knowing (in the web app, or before pcb emailed anybody): one
// above own, the series' as stored, as far as can be told.
func (pl *planner) dateFloor(o *seriesDate, own int) int {
	least := max(pl.d.LeastDates[o.rid], pl.d.AboveDates[o.rid], pl.d.AboveSeries)
	if o.restored && !o.over {
		least = max(least, own+2)
	}
	return least
}

// toldOfDates is the lowest SEQUENCE of an email about the whole series, c now
// and series as stored, whose guests may know a date of it by a higher one than
// own, the series' stored one: they would drop the email for that date. It counts
// each date the email says something of without an event of its own: one on the
// rule now, or that was and is no more. cancel: it cancels them all, those its
// guests have cancelled already included: one invited again once such a date is
// back would drop it otherwise, and only this number, kept, says so. own when no
// date is above it.
func (pl *planner) toldOfDates(c, series ical.Component, list []*seriesDate, own int, cancel bool) int {
	out := own
	c, series = ical.TimedExdates(c), ical.TimedExdates(series)
	apart := map[int64]bool{} // the email says it itself, by its own SEQUENCE
	for _, o := range list {
		apart[o.rid] = o.we != nil && !cancel
		if apart[o.rid] {
			continue
		}
		if o.restored && !cancel {
			out = max(out, pl.dateFloor(o, own))
		}
		if o.row == nil || !cancel && o.was == nil && !o.restored { // cancelled already, and stays so
			continue
		}
		if seq, _ := sequence(o.row.stored); seq > own {
			out = max(out, seq+1)
		}
	}
	for rid, least := range pl.d.LeastDates {
		if least <= max(out, own+1) || apart[rid] { // told at own at most: the series' own number will do
			continue
		}
		_, on := ical.OccurrenceAt(c, rid)
		_, was := ical.OccurrenceAt(series, rid)
		if on || was || cancel {
			out = least
		}
	}
	return out
}

// keptAbove is the lowest SEQUENCE of what is next said of the whole series,
// stored at own, to guests who may have been told more of it than its row says: a
// cancellation of the meeting, or of their place on it.
func (pl *planner) keptAbove(own int) int {
	least := pl.d.LeastSequence
	if pl.d.ToldSeries > own {
		least = max(least, pl.d.ToldSeries+1)
	}
	return least
}

// newest is the lowest SEQUENCE of what is said of a meeting as a whole, a new one
// or its deletion, for whoever was told anything of it.
func (pl *planner) newest() int {
	return max(pl.keptAbove(0), highest(pl.d.LeastDates), pl.d.AboveSeries, highest(pl.d.AboveDates))
}

// datesTold are the dates of list the save leaves without a row of their own that
// the guests know, or are now told of, by a SEQUENCE above seq, the series':
// nothing in Proton says so any more. One whose place in the rule is still to come
// counts, although it was moved to a day that is over.
func (pl *planner) datesTold(uid string, list []*seriesDate, seq int, apart []*seriesDate) []store.LastTold {
	var out []store.LastTold
	for _, o := range list {
		if o.we != nil || !o.until.After(pl.d.Now) {
			continue
		}
		last := 0
		if o.row != nil {
			last, _ = sequence(o.row.stored)
		}
		if slices.Contains(apart, o) {
			last = max(last, o.seq)
		}
		if last > seq {
			out = append(out, store.LastTold{UID: uid, RecurrenceID: new(o.rid), Sequence: last, Until: o.until})
		}
	}
	return out
}

// answerKey is the key of a guest's answer, by X-PM-TOKEN, in
// InviteWrite.Statuses: a guest answers for the series (rid nil), and for each
// changed date, under one token.
func answerKey(rid *int64, token string) string {
	if rid == nil {
		return token
	}
	return token + "@" + strconv.FormatInt(*rid, 10)
}

// statusesOf are InviteWrite.Statuses: the answers on the rows as they are,
// but for a date that is over, whose answers no write resets; and, for the dates
// the save adds or gives their guests, the series' answers they start with, or none
// when their guests are asked again.
func (pl *planner) statusesOf(master *row, list []*seriesDate) (map[string]int, error) {
	out := map[string]int{}
	add := func(r *row, rid *int64, as func(int) int) error {
		answers, _, err := r.rowFields()
		for _, a := range answers {
			out[answerKey(rid, a.Token)] = as(a.Status)
		}
		return err
	}
	same := func(n int) int { return n }
	if err := add(master, nil, same); err != nil {
		return nil, err
	}
	for _, o := range list {
		var err error
		switch {
		case o.we == nil:
		case o.row != nil && !o.bare && !o.over:
			err = add(o.row, &o.rid, same)
		case o.row != nil && !o.bare:
		case o.asks && !o.over:
			err = add(master, &o.rid, func(int) int { return 0 })
		default:
			err = add(master, &o.rid, same)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// dateEmails are the emails about the occurrences of list alone, the deleted
// ones first: each to its guests but those of except, who are told by an email
// about the series.
func (pl *planner) dateEmails(master *row, list []*seriesDate, organizer ical.Property, except func(guest) bool) ([]InviteGroup, error) {
	var cancels, updates []InviteGroup
	for _, o := range list {
		if !o.told() {
			continue
		}
		var to []guest
		for _, g := range pl.emailed(o.guests) {
			if !g.added && !except(g) {
				to = append(to, g)
			}
		}
		if len(to) == 0 {
			continue
		}
		g := InviteGroup{Kind: mail.KindCancel, To: addresses(to), RecurrenceID: new(o.rid), Ends: o.ends, NoRow: o.we == nil}
		if o.is == nil {
			g.Events = []ical.Component{meetingOf(*o.was, organizer, o.guests, o.seq)}
			cancels = append(cancels, g)
			continue
		}
		if o.differs {
			return nil, refused(RefuseAttendeeChange, reasonDateGuests)
		}
		ev, err := pl.dateEvent(master, o, organizer)
		if err != nil {
			return nil, err
		}
		g.Kind, g.Update, g.Changed, g.Events = mail.KindUpdate, true, fieldsOf(o.changed), []ical.Component{ev}
		updates = append(updates, g)
	}
	return append(cancels, updates...), nil
}

// dateEvent is o as an email gives it, its guests' answers on their lines.
func (pl *planner) dateEvent(master *row, o *seriesDate, organizer ical.Property) (ical.Component, error) {
	answers := o.row
	if answers == nil || o.bare {
		answers = master
	}
	guests, err := pl.withAnswers(answers, o.guests, o.asks && !o.over)
	if err != nil {
		return ical.Component{}, err
	}
	return meetingOf(*o.is, organizer, guests, o.seq), nil
}

// allFields are what the emails about list's occurrences would say changed, for
// the one email that stands for them all.
func allFields(changed []string, list []*seriesDate) []mail.Field {
	changed = slices.Clone(changed)
	for _, o := range list {
		if o.told() {
			changed = append(changed, o.changed...)
			if o.is == nil {
				changed = append(changed, "DTSTART")
			}
		}
	}
	return fieldsOf(changed)
}

// cancelledOf is InviteWrite.Cancelled for list: the one occurrence an EXDATE
// of the save deletes. Of several, Proton's field could name one at most as far
// as is known, and a write refused after the emails would be the worse end: their
// guests have the emails.
func cancelledOf(list []*seriesDate, organizer ical.Property) *ical.Component {
	var out *ical.Component
	for _, o := range list {
		if !o.excluded || !o.told() {
			continue
		}
		if out != nil {
			return nil
		}
		out = new(meetingOf(*o.was, organizer, nil, o.seq))
	}
	return out
}

// cancelledContent is Body.CancelledOccurrenceContent of the write of c over r,
// a series' row: the occurrence it cancels (Defaults.Cancelled), unless r
// excludes it already, when a guest of c has a Proton address.
func (pl *planner) cancelledContent(r *row, c ical.Component) (events.PartList, error) {
	if pl.d.Cancelled == nil || pl.d.GuestKey == nil || !isMaster(c) {
		return nil, nil
	}
	rid, ok := ical.RecurrenceID(*pl.d.Cancelled)
	c = ical.TimedExdates(c)
	if !ok || ical.Excludes(ical.TimedExdates(r.stored), rid) || !ical.Excludes(c, rid) {
		return nil, nil
	}
	if !slices.ContainsFunc(pl.guestsOf(c), func(g guest) bool { return pl.d.GuestKey(g.email) != nil }) {
		return nil, nil
	}
	parts, _, err := ical.Patch(nil, *pl.d.Cancelled)
	if err != nil {
		return nil, asRefusal(err)
	}
	signed := map[ical.PartKind][]byte{ical.SharedSigned: parts[ical.SharedSigned]}
	sealed, err := cards.Seal(signed, cards.SealKeys{Signer: pl.d.Signer, Update: true})
	if err != nil {
		return nil, asRefusal(err)
	}
	return sealed.SharedEventContent, nil
}

// datesBefore are the operations that make the dates of list the save adds to
// master, without their guests (InviteWrite.Before).
func (pl *planner) datesBefore(master *row, list []*seriesDate, organizer ical.Property) ([]events.Op, error) {
	var out []events.Op
	for _, o := range list {
		if o.we == nil || o.row != nil {
			continue
		}
		bare := *o.we
		bare.Comp = meetingLines(bare.Comp, &organizer, nil)
		_, op, err := pl.create(bare, o.seq, master)
		if err != nil {
			return nil, err
		}
		// Proton refuses a date of such a series (planner.mirror), and the email
		// needs the date's row: this one write cannot wait for the emails. When none
		// leaves it stays, so the series' ETag is new although nothing was saved, and
		// the app that saves again under the old one is told to read first (412).
		if len(out) == 0 && !hasSequence(master.stored) {
			zero, err := pl.sequenceZero(master)
			if err != nil {
				return nil, err
			}
			out = append(out, zero)
		}
		out = append(out, op)
	}
	return out, nil
}

// sequenceZero writes r, stored without one, as it is with SEQUENCE:0.
func (pl *planner) sequenceZero(r *row) (events.Op, error) {
	c := r.stored.Clone()
	setSequence(&c, 0)
	parts, _, err := ical.Patch(r.parts, c)
	if err != nil {
		return events.Op{}, asRefusal(err)
	}
	sealed, err := pl.reseal(r, parts)
	if err != nil {
		return events.Op{}, err
	}
	attendees, isOrganizer, err := r.rowFields()
	if err != nil {
		return events.Op{}, err
	}
	_, keep, err := pl.storedNotifications(r)
	if err != nil {
		return events.Op{}, err
	}
	return events.Op{Update: &events.Update{ID: r.ID, Body: events.Body{
		WireEvent: sealed, Attendees: attendees, Notifications: keep, Color: rowColor(r), IsOrganizer: isOrganizer,
	}}}, nil
}

// dateStatuses are the answers of c's guests on a new date of master, a
// meeting: what Defaults.Statuses says of the date, else the series', else none.
func (pl *planner) dateStatuses(master *row, c ical.Component) (events.AttendeeList, error) {
	stored, _, err := master.rowFields()
	if err != nil {
		return nil, err
	}
	out := newStatuses(c)
	rid, _ := ical.RecurrenceID(c)
	for i, a := range out {
		if j := slices.IndexFunc(stored, func(s events.Attendee) bool { return s.Token == a.Token }); j >= 0 {
			out[i] = stored[j]
		}
		if n, ok := pl.d.Statuses[answerKey(&rid, a.Token)]; ok {
			out[i].Status = n
		}
	}
	return out, nil
}
