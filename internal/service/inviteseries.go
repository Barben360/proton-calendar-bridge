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
	excluded bool // by an EXDATE the save adds
	differs  bool // its guests are not the series', in Proton already
}

// told reports whether o's guests have something to be told.
func (o *seriesDate) told() bool {
	return !o.over && o.was != nil && (o.is == nil || len(o.changed) > 0)
}

// appears reports whether the save makes an occurrence where the guests know
// none: one brought back, or a date off the rule.
func (o *seriesDate) appears() bool { return !o.over && o.was == nil && o.is != nil }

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
	if master != nil {
		for _, rid := range ical.Exdates(c) {
			if _, kept := in.Exceptions[rid]; !kept && !ical.Excludes(master.stored, rid) {
				at(rid).excluded = true
			}
		}
		for _, rid := range ical.Exdates(master.stored) {
			if !ical.Excludes(c, rid) {
				at(rid)
			}
		}
	}
	out := make([]*seriesDate, 0, len(dates))
	for _, rid := range sortedKeys(dates) {
		o := dates[rid]
		if o.row != nil {
			o.was = &o.row.stored
		} else if master != nil {
			if ev, ok := ical.OccurrenceAt(master.stored, rid); ok {
				o.was = &ev
			}
		}
		if o.we != nil {
			o.is = &o.we.Comp
		} else if ev, ok := ical.OccurrenceAt(c, rid); ok {
			o.is = &ev
		}
		if o.was != nil && o.is != nil {
			o.changed, o.moved = changesOf(*o.was, *o.is)
		}
		o.over = true
		for _, ev := range []*ical.Component{o.was, o.is} {
			if ev == nil {
				continue
			}
			ends, over := pl.over(lastEnd(ical.Component{}, []ical.Component{*ev}, time.UTC), *ev)
			o.over = o.over && over
			if ends.After(o.ends) {
				o.ends = ends
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// seriesOver is over for the series master and its changed dates, each read by
// its own days or hours.
func (pl *planner) seriesOver(master ical.Component, dates []ical.Component) (time.Time, bool) {
	ends, _ := pl.over(lastEnd(master, dates, time.UTC), master)
	if ends.IsZero() {
		return ends, false
	}
	for _, c := range dates {
		if last, _ := pl.over(lastEnd(ical.Component{}, []ical.Component{c}, time.UTC), c); last.After(ends) {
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

// dateGuests sets the guests of o, an occurrence of a series whose guests go
// from stored to guests. The change of the series' is every date's: an app may
// send a date with the guests it had, or with the new ones. Anything else is
// refused, as Proton changes guests on the whole series only; but a date whose
// guests differ in Proton already, sent back so, stays as it is.
func (pl *planner) dateGuests(o *seriesDate, master *row, stored, guests, removed []guest) error {
	was := stored // who knows o
	if o.row != nil {
		was = pl.guestsOf(o.row.stored)
	}
	switch {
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

// datesAlone plans changed dates whose series is gone: a save that no guest
// would notice, or without a guest. An email about them has no meeting to name.
func (pl *planner) datesAlone(rows []*row, exceptions map[int64]*row, in ical.Incoming) (WritePlan, error) {
	in = pl.withoutSelf(nil, exceptions, in)
	same := in.Master == nil && len(in.Exceptions) == len(exceptions)
	for rid, we := range in.Exceptions {
		r := exceptions[rid]
		if r == nil || !same {
			return WritePlan{}, refused(RefuseAttendeeChange, reasonOneOccurrence)
		}
		c, err := pl.prepared(we)
		if err != nil {
			return WritePlan{}, err
		}
		if changed, _ := visibleChanges(r, c); len(changed) > 0 {
			same = false
		}
	}
	if !same {
		return WritePlan{}, refused(RefuseAttendeeChange, reasonOneOccurrence)
	}
	return pl.mirror(rows, in)
}

// dateSequence sets o's SEQUENCE: that of its row, or of the series as stored
// (own), one more when it moves or is deleted, and never under least, the
// series' new one (Proton refuses a lower one).
func (o *seriesDate) dateSequence(own, least int, fresh bool) {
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
// the save adds, the series' answers they start with, or none when their guests
// are asked again.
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
		case o.row != nil && !o.over:
			err = add(o.row, &o.rid, same)
		case o.row == nil && o.asks && !o.over:
			err = add(master, &o.rid, func(int) int { return 0 })
		case o.row == nil:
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
		g := InviteGroup{Kind: mail.KindCancel, To: addresses(to), RecurrenceID: new(o.rid), Ends: o.ends}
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
	if answers == nil {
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
	if !ok || ical.Excludes(r.stored, rid) || !ical.Excludes(c, rid) {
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
		if len(out) == 0 && !hasSequence(master.stored) { // Proton refuses a date of such a series (planner.mirror)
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
