package service

// The planning of whom a save must tell (design 2026-12-20-invites §7.2):
// the guests of a meeting the account organises. Like the rest of the
// planner (writeplan.go), it does no I/O.

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// InviteWrite is what a save or a delete tells a meeting's guests, and what
// it writes once they are told (design §7.1): Before is sent, then an email
// per group, then Body is written (PlanTold) or, with Delete, the event
// deleted (PlanDelete).
type InviteWrite struct {
	Groups []InviteGroup // one email each, in sending order
	// Before creates a new meeting, and every changed date the save adds to a
	// series, without its guests: their email names its row. The series' own row
	// is given a SEQUENCE first when it has none.
	Before []events.Op
	// Body is the meeting to write: the client's, with its organizer, its
	// guests' lines as stored (X-PM-TOKEN included, which ical.ParseWrite
	// drops) and its SEQUENCE. Zero with Delete.
	Body   ical.Incoming
	Delete bool
	// Deleted are the IDs of the exception rows the save deletes, and Cancelled
	// the one occurrence it cancels, for the Proton guests' own calendars
	// (events.Body.CancelledOccurrenceContent); nil when it cancels none, or
	// several.
	Deleted   []string
	Cancelled *ical.Component
	// Statuses are the guests' answers on the rows, by answerKey, as the guests
	// are told (Defaults.Statuses); those of a changed date the save adds are
	// what its row starts with. nil for a new meeting and with Delete.
	Statuses map[string]int
	// Filled: the save gives its guests to a stored date that had none
	// (seriesDate.bare).
	Filled bool
	// Planned is what the guests see of each row the save is planned on, and Own
	// what tells the account on a row from its guests (planner.plannedOn).
	Planned []store.SeenRow
	Own     []string
	// Ends is when the meeting is over (planner.over), before or after the
	// save, whichever is later: nobody needs the write after it. Zero for no
	// end.
	Ends time.Time
}

// defaults is d for writing i, its guests told (PlanTold).
func (i *InviteWrite) defaults(d Defaults) Defaults {
	d.Statuses, d.Deleted, d.Cancelled = i.Statuses, i.Deleted, i.Cancelled
	return d
}

// InviteGroup is one email: what its guests are told, and of which events.
type InviteGroup struct {
	Kind         mail.InviteKind
	Update       bool     // a REQUEST to guests who stay
	To           []string // addresses, as their ATTENDEE lines spell them
	RecurrenceID *int64   // the occurrence it is about; nil: the whole meeting
	NoRow        bool     // that occurrence has no row of its own once the save is written
	Changed      []mail.Field
	Ends         time.Time // when the occurrence is over; zero: the write's
	// Events are the master then its exceptions, or one occurrence, as
	// mail.BuildInvite takes them: SEQUENCE set, and in a REQUEST each guest's
	// answer so far as PARTSTAT.
	Events []ical.Component
}

// The refusals of a meeting's save.
const (
	reasonOtherOrganizer = "the event has another organizer: pcb invites guests only in the account's name"
	reasonGuestAddress   = "a guest has no email address"
	// reasonOneOccurrence is for what design §7.2 does not list: an occurrence
	// off the rule, and dates to come whose series is gone, changed.
	reasonOneOccurrence = "this change of one occurrence of a meeting with guests is not supported"
	reasonDateGuests    = "one occurrence of a meeting cannot have guests of its own: change them on the whole series"
	reasonMeetingGone   = "the meeting is no longer in Proton"
)

// guest is one ATTENDEE of a meeting.
type guest struct {
	line  ical.Property // as stored, or as it will be
	email string        // the address, as the line spells it
	key   string        // its canonical form (planner.canonical)
	added bool          // not in the stored event
}

// silent reports whether g's line says that the server emails them nothing
// (SCHEDULE-AGENT=CLIENT or NONE, RFC 6638 §7.1): stored with the guest, so
// that no later save emails them either.
func (g guest) silent() bool { return scheduleAgent(g.line) != "" }

// is reports whether g and o are one guest: one canonical address, or one
// X-PM-TOKEN, which stands on it and tells so when it was not asked.
func (g guest) is(o guest) bool {
	token, _ := g.line.Param("X-PM-TOKEN")
	other, _ := o.line.Param("X-PM-TOKEN")
	return g.key == o.key || token != "" && token == other
}

// scheduleAgent is an ATTENDEE's SCHEDULE-AGENT when it is CLIENT or NONE,
// in upper case, else "".
func scheduleAgent(p ical.Property) string {
	v, _ := p.Param("SCHEDULE-AGENT")
	if v = strings.ToUpper(strings.TrimSpace(v)); v == "CLIENT" || v == "NONE" {
		return v
	}
	return ""
}

// PlanTold plans writing body, an InviteWrite's, over the event's rows as
// they are now, its guests told: it tells nobody. The guests' answers are
// the rows' own, unless the write moves the meeting. A body written already
// plans nothing, so a write whose outcome was lost can be planned again. A
// meeting without rows was deleted meanwhile: refused, never made again. An
// added guest without X-PM-TOKEN is a fault: Proton would never apply their
// answer.
//
// An exception row the body does not hold is deleted when the save said so
// (Defaults.Deleted), and stays otherwise: it was made in Proton after the save
// was planned, and nobody asked for its deletion.
func PlanTold(current Group, body ical.Incoming, d Defaults) (WritePlan, error) {
	pl, rows, inv, err := newPlanner(current, body, d)
	switch {
	case err != nil:
		return WritePlan{}, err
	case inv:
		return WritePlan{}, refused(RefuseInvitation, reasonInvitation)
	case len(rows) == 0:
		return WritePlan{}, refused(RefuseUnsupportedChange, reasonMeetingGone)
	}
	master, exceptions := splitRows(rows)
	untokened := func(we ical.WriteEvent, stored ...*row) bool {
		return slices.ContainsFunc(we.Comp.Props(), func(p ical.Property) bool {
			if token, _ := p.Param("X-PM-TOKEN"); !strings.EqualFold(p.Name, "ATTENDEE") || token != "" {
				return false
			}
			return !slices.ContainsFunc(stored, func(r *row) bool {
				if r == nil {
					return false
				}
				_, has := attendeeLine(r.stored, calAddress(p.Value))
				return has
			})
		})
	}
	fault := body.Master != nil && master != nil && untokened(*body.Master, master)
	for rid, we := range body.Exceptions { // a date without a row, or guests, takes the series'
		fault = fault || untokened(we, exceptions[rid], master)
	}
	if fault {
		return WritePlan{}, errors.New("planning a write: an added guest has no X-PM-TOKEN")
	}
	pl.meeting, pl.asked, pl.keep = true, true, true
	return pl.mirror(rows, body)
}

// PlanDeleteTelling is PlanDelete, telling the guests of a meeting the
// account organises (Defaults.Invites). Nobody is told of one that is over,
// nor of one pcb cannot read or whose parts are not proven the account's: it
// can still be deleted (ruling M4-R27), but its guest list is not to be
// trusted with an email.
func PlanDeleteTelling(current Group, d Defaults) (WritePlan, error) {
	p, err := PlanDelete(current)
	if err != nil || !d.Invites {
		return p, err
	}
	if d.Own == nil {
		return WritePlan{}, errors.New("planning a delete: the account's addresses are unknown")
	}
	rows, inv, unproven := checkGroup(withoutPersonal(current), d.Own)
	pl := planner{d: d}
	if unproven != nil || inv {
		if !inv {
			p.Untold = pl.untold(current)
		}
		return p, nil // deleted all the same, nobody told
	}
	master, exceptions := splitRows(rows)
	if master == nil {
		p, err := pl.deleteDates(p, rows, exceptions)
		if p.Invite != nil {
			pl.plannedOn(p.Invite, withoutPersonal(current))
		}
		return p, err
	}
	ends, over := pl.seriesOver(master.stored, storedDates(exceptions))
	if over || len(pl.d.Reached) == 0 && !slices.ContainsFunc(rows, func(r *row) bool { return pl.hasGuest(r.stored) }) {
		return p, nil
	}
	// One cancellation of the whole UID, to whoever knows some of it, and newer
	// than all of it, the dates told of that have no row any more included.
	guests := pl.storedGuests(master)
	seq, _ := sequence(master.stored)
	for _, rid := range sortedKeys(exceptions) {
		r := exceptions[rid]
		date, _ := sequence(r.stored)
		seq = max(seq, date)
		for _, g := range pl.storedGuests(r) {
			if !slices.ContainsFunc(guests, g.is) {
				guests = append(guests, g)
			}
		}
	}
	strangers := pl.strangers(current.UID, guests, nil)
	guests = append(guests, strangers...)
	to := pl.emailed(guests)
	if len(to) == 0 {
		return p, nil
	}
	organizer, err := pl.organizer()
	if err != nil {
		return WritePlan{}, err
	}
	out := WritePlan{Invite: &InviteWrite{
		Groups: []InviteGroup{{Kind: mail.KindCancel, To: addresses(to),
			Events: []ical.Component{meetingOf(master.stored, organizer, guests, max(seq+1, pl.newest()))}}},
		Delete: true, Ends: ends,
	}}
	pl.plannedOn(out.Invite, withoutPersonal(current))
	if evs := eventsAt(rows, nil); pl.maybeSelf(evs) || pl.d.Canonical == nil && len(strangers) > 0 {
		out.Unresolved = pl.unresolved(evs, strangers)
	}
	return out, nil
}

// untold is g, a meeting whose parts are not proven the account's, when it
// seems to be one the account organises, with guests, and not over; else nil.
// The columns Proton serves in clear say so, and the parts when they can be
// read.
func (pl *planner) untold(g Group) *UntoldMeeting {
	var out *UntoldMeeting
	for i := range g.Rows {
		r := &g.Rows[i]
		var meta struct {
			IsOrganizer int
			Attendees   []struct{ Token string }
		}
		if json.Unmarshal(r.Raw, &meta) != nil || meta.IsOrganizer != 1 || len(meta.Attendees) == 0 {
			continue
		}
		title := ""
		if ev, err := ical.MergeEvent(texts(r.Event.Parts)); err == nil && !r.Placeholder {
			if _, over := pl.over(lastEnd(ev, nil, time.UTC), ev); over || !pl.hasGuest(ev) {
				continue
			}
			title = titleOf(ev)
		} else if r.RRule == "" && r.End != 0 && !time.Unix(r.End, 0).Add(12*time.Hour).After(pl.d.Now) {
			continue
		}
		if out == nil || r.RecurrenceID == nil {
			out = &UntoldMeeting{Title: title}
		}
	}
	return out
}

// invites reports whether g, or in over it (nil: a delete), has guests the
// account may have emailed, or would. A row whose guests cannot be read is
// told by its columns in clear; someone else's invitation has none.
func (pl *planner) invites(g Group, in *ical.Incoming) bool {
	guests := false
	for i := range g.Rows {
		r := &g.Rows[i]
		var meta struct {
			AddressKeyPacket json.RawMessage
			IsOrganizer      int
			Attendees        []struct{ Token string }
		}
		columns := json.Unmarshal(r.Raw, &meta) == nil && meta.IsOrganizer == 1 && len(meta.Attendees) > 0
		if invitationRow(r, meta.AddressKeyPacket, pl.d.Own) {
			return false
		}
		if ev, err := ical.MergeEvent(texts(r.Event.Parts)); err == nil && !r.Placeholder && r.Event.SkippedParts == 0 {
			guests = guests || pl.hasGuest(ev)
		} else {
			guests = guests || columns
		}
	}
	if in == nil {
		return guests
	}
	if in.Master != nil {
		guests = guests || pl.hasGuest(in.Master.Comp)
	}
	for _, we := range in.Exceptions {
		guests = guests || pl.hasGuest(we.Comp)
	}
	return guests
}

// titleOf is c's SUMMARY as text.
func titleOf(c ical.Component) string {
	p, _ := c.Get("SUMMARY")
	return ical.UnescapeText(p.Value)
}

// withoutPersonal is g without its rows' personal parts, readable or not:
// they say nothing of the guests.
func withoutPersonal(g Group) Group {
	g.Rows = slices.Clone(g.Rows)
	for i := range g.Rows {
		ev := &g.Rows[i].Event
		ev.SkippedParts = 0
		ev.Parts = slices.DeleteFunc(slices.Clone(ev.Parts), func(p cards.Part) bool { return p.Kind == cards.Personal })
	}
	return g
}

// organised plans in over an event of the account's own, with
// Defaults.Invites. Without a guest on either side it is any event's plan,
// less the person's own ATTENDEE line (Thunderbird adds the organizer as
// CHAIR). A meeting goes to planner.single. An event that names another
// organizer and has attendees is refused, as an invitation.
//
// Whom it tells, or whether it is refused, may hang on whether an attendee is
// the account under another spelling, or two are one guest: Proton is asked first
// (WritePlan.Unresolved).
func (pl *planner) organised(rows []*row, in ical.Incoming) (WritePlan, error) {
	if claimsInvitation(in, pl.d.Own) {
		return WritePlan{}, refused(RefuseInvitation, reasonOtherOrganizer)
	}
	if in.Master != nil && len(rows) == 0 {
		if seq, _ := sequence(in.Master.Comp); seq < pl.newest() {
			we := *in.Master
			we.Comp = we.Comp.Clone()
			setSequence(&we.Comp, pl.newest())
			in.Master = &we
		}
	}
	master, exceptions := splitRows(rows)
	guests := in.Master != nil && pl.hasGuest(in.Master.Comp)
	for _, we := range in.Exceptions {
		guests = guests || pl.hasGuest(we.Comp)
	}
	for _, r := range rows {
		guests = guests || pl.hasGuest(r.stored)
	}
	if !guests {
		return pl.mirror(rows, pl.withoutSelf(master, exceptions, in))
	}
	var p WritePlan
	var err error
	if in.Master == nil {
		p, err = pl.datesAlone(rows, exceptions, in)
	} else {
		p, err = pl.single(master, exceptions, in)
	}
	evs := eventsAt(rows, &in)
	switch unsure := pl.maybeSelf(evs); {
	case errors.Is(err, errUndecided) || err != nil && unsure:
		return WritePlan{Unresolved: pl.unresolved(evs), Undecided: true}, nil
	case p.Invite != nil && unsure || len(p.Unresolved) > 0 && len(exceptions)+len(in.Exceptions) > 0:
		p.Unresolved = pl.unresolved(evs)
	}
	return p, err
}

// single plans the save of a meeting (master nil: a new one), its rule and its
// changed dates (exceptions, as stored) included, by design §7.2's table: a
// CANCEL to the guests removed, a REQUEST to those who stay when something they
// see changed, a REQUEST to those added, each of the whole series; then, to
// those who stay and got none, an email per occurrence changed or deleted
// (dateEmails). When there is nobody to email, or the meeting was over and stays
// so, the plan is the write alone, its guests changed like the rest.
//
// SEQUENCE is pcb's, whatever the client sent: the stored one, one more when
// the time, the all-day or the rule changes, and more when the guests were told
// more (the table below). It rises only with an email of the series to every
// guest who stays (ruling R34): Proton's web app drops an answer to any other
// SEQUENCE than the row's. So one removed is told so by a higher one when they know
// a date by a higher one, which the row does not take and the journal keeps
// (Defaults.ToldSeries); and somebody added while it keeps one is invited at it,
// with an update to the others. Whoever a save given up reached is told with
// anybody else: one on the meeting by an update, another by a CANCEL.
// A stored guest keeps their line; the organizer is the calendar's address.
//
// The SEQUENCE of each kind of email is the highest of its floors: a calendar
// drops what is older than what it holds.
//
//	REQUEST, a new meeting  The client's; newest: above all that is kept of the UID,
//	                        as whoever was told any of it may be invited again.
//	REQUEST, who stays      The stored one, one more when the meeting moves;
//	                        toldOfDates: above each date it speaks for, whose row it
//	                        deletes or whose number is kept (LeastDates); keptAbove:
//	                        above a cancellation of the meeting (LeastSequence) or a
//	                        guest's (ToldSeries), who may be back; aboveGivenUp: above
//	                        what a save given up told.
//	REQUEST, who is added   As for who stays, but at ToldSeries, not above: only they
//	                        may know it. Without toldOfDates when no email goes to
//	                        those who stay: nobody else knows those dates.
//	CANCEL, who is off      The stored one, as leaving moves nothing; toldOfDates and
//	                        aboveGivenUp, of every date, as it cancels them all;
//	                        LeastSequence. Not ToldSeries, told to others.
//	REQUEST or CANCEL of    Its row's, or its series' when it has none, one more when
//	one date, and its event it moves or goes; never under its series'; dateFloor:
//	in a series' email      above what is kept of it (LeastDates, AboveDates,
//	(dateSequence)          AboveSeries); LeastSequence. One nothing is told of: as
//	                        what is kept of it when its row is new (LeastDates), and
//	                        above AboveDates with an email of the series.
//	CANCEL of the meeting   One above every row of it; newest.
//	(PlanDeleteTelling)
//	CANCEL of dates alone   One above the date's row; LeastSequence, LeastDates,
//	(deleteDates)           AboveSeries and AboveDates.
//
// LeastDates, LeastSequence, AboveSeries and AboveDates are one above the number
// told, ToldSeries is that number.
func (pl *planner) single(master *row, exceptions map[int64]*row, in ical.Incoming) (WritePlan, error) {
	c, err := pl.prepared(*in.Master)
	if err != nil {
		return WritePlan{}, err
	}
	dates, err := pl.occurrences(master, exceptions, in, c)
	if err != nil {
		return WritePlan{}, err
	}
	var rows []*row
	var stored []guest
	var changed []string
	var moved bool
	own := 0 // the SEQUENCE stored
	seq, hasSeq := sequence(c)
	ends, over := pl.seriesOver(c, keptDates(dates))
	if master != nil {
		rows, stored = []*row{master}, pl.storedGuests(master)
		for _, rid := range sortedKeys(exceptions) {
			rows = append(rows, exceptions[rid])
		}
		changed, moved = visibleChanges(master, c)
		var has bool
		own, has = sequence(master.stored)
		if seq = own; moved {
			seq = own + 1
		}
		hasSeq = hasSeq || has || seq > 0
		was, wasOver := pl.seriesOver(master.stored, storedDates(exceptions))
		over = over && wasOver
		if was.IsZero() || !ends.IsZero() && was.After(ends) {
			ends = was
		}
	}
	guests, removed, err := pl.guestsAfter(stored, c, in.UID)
	if err != nil {
		return WritePlan{}, err
	}
	stay, added := split(guests)
	if len(added) > 0 {
		if err := pl.knowsSelf(); err != nil {
			return WritePlan{}, err
		}
	}
	differ := false
	for _, o := range dates {
		if err := pl.dateGuests(o, master, stored, guests, removed); err != nil {
			return WritePlan{}, err
		}
		o.asks = o.moved || o.astray || o.row == nil && moved
		differ = differ || o.differs
	}

	// Whom the emails of the series tell: gone, updated and invited.
	var gone, updated, invited []guest
	var updatedFields []mail.Field
	var about []*seriesDate // told apart
	// The lowest SEQUENCE of an email of the series to those who stay.
	forAll := func() int {
		if master == nil {
			return 0
		}
		return max(pl.toldOfDates(c, master.stored, dates, own, false), pl.keptAbove(own), pl.aboveGivenUp(dates, false))
	}
	var strangers []guest // told that they are out with whatever is told
	if master != nil && !over {
		strangers = pl.emailed(pl.strangers(in.UID, stored, guests))
	}
	if !over {
		// One who stays under another spelling is not told they are out.
		gone = slices.DeleteFunc(pl.emailed(removed), func(g guest) bool {
			return slices.ContainsFunc(guests, g.is)
		})
		invited, updated, updatedFields = pl.emailed(added), pl.emailed(stay), fieldsOf(changed)
		if len(changed) == 0 {
			known := updated
			pl.tellsBare(dates, known, invited, len(gone) > 0)
			for _, o := range dates {
				if o.told() && len(known) > 0 {
					about = append(about, o)
				}
				if o.appears() && len(known) > 0 {
					return WritePlan{}, refused(RefuseAttendeeChange, reasonOneOccurrence)
				}
			}
			tells := len(gone)+len(invited)+len(about) > 0
			// Nothing new of the series, but for those who missed an email, or hold what
			// a save given up told them.
			updated = slices.DeleteFunc(slices.Clone(known), func(g guest) bool { return !tells || !pl.behind(g, about) })
			if !tells {
				strangers = nil
			}
			gone = append(gone, strangers...)
			emails := len(about)
			for _, to := range [][]guest{gone, updated, invited} {
				emails += min(len(to), 1)
			}
			// The row's SEQUENCE rises: for all, or for none.
			rises := master != nil && (len(updated) > 0 && forAll() > own || len(updated)+len(invited) > 0 && pl.datesAbove(dates) ||
				len(invited) > 0 && max(pl.d.ToldSeries, pl.d.LeastSequence, pl.aboveGivenUp(dates, false)) > own)
			if rises || emails > maxSaveEmails {
				updated, updatedFields, about = known, allFields(changed, about), nil
			}
		} else {
			if len(gone)+len(updated)+len(invited) == 0 {
				strangers = nil
			}
			gone = append(gone, strangers...)
		}
	}
	telling := len(gone)+len(updated)+len(invited)+len(about) > 0
	if len(updated)+len(invited) > 0 {
		for _, o := range dates {
			if o.again && !o.restored { // the email of the series has it
				o.give()
			}
		}
	}
	goneSeq := 0 // of the cancellation
	if master != nil {
		if len(gone) > 0 {
			// The number kept for another guest taken off does not count: nobody on the
			// meeting was told it, and it would rise with every guest replaced.
			goneSeq = max(pl.toldOfDates(c, master.stored, dates, own, true), pl.d.LeastSequence, pl.aboveGivenUp(dates, true))
		}
		switch {
		case len(invited) > 0:
			// At the number kept, not above: they may be the one told it, and a later
			// email of the same SEQUENCE replaces it.
			if seq = max(seq, pl.d.ToldSeries, pl.d.LeastSequence, pl.aboveGivenUp(dates, false)); len(updated) > 0 {
				seq = max(seq, pl.toldOfDates(c, master.stored, dates, own, false))
			}
		case len(updated) > 0:
			seq = max(seq, forAll())
		}
		hasSeq = hasSeq || seq > 0
	}
	filled := false
	for _, o := range dates {
		if !o.bare || o.we == nil {
			continue
		}
		// Sent without guests, as it was served, it is given them with an email
		// that has it, and stays so otherwise: its alarms alone tell nobody.
		if o.unsaid && len(updated)+len(invited) == 0 && !slices.Contains(about, o) {
			o.guests, o.bare = pl.guestsOf(o.row.stored), false
			continue
		}
		filled = true
	}

	// The organizer's line: as stored while nothing the guests know changes.
	organizerOf := func(r *row, as bool) (*ical.Property, error) {
		if r != nil && as {
			p, ok := r.stored.Get("ORGANIZER")
			if !ok {
				return nil, nil
			}
			return &p, nil
		}
		p, err := pl.organizer()
		return &p, err
	}
	sameGuests := len(removed)+len(added) == 0
	organizer, err := organizerOf(master, sameGuests && len(changed) == 0)
	if err != nil {
		return WritePlan{}, err
	}
	body := in
	we := *in.Master
	we.Comp = meetingLines(c, organizer, guests)
	if hasSeq {
		setSequence(&we.Comp, seq)
	}
	body.Master = &we
	body.Exceptions = make(map[int64]ical.WriteEvent, len(in.Exceptions))
	for _, o := range dates {
		pl.dateSequence(o, own, seq, master == nil, len(updated)+len(invited) > 0)
		if o.we == nil {
			continue
		}
		r := o.row
		if r == nil { // a new date's is its series'
			r = master
		}
		keeps := sameGuests && len(o.changed) == 0 && !o.bare || o.unsaid && !o.bare
		p, err := organizerOf(r, keeps)
		if err != nil {
			return WritePlan{}, err
		}
		o.we.Comp = meetingLines(o.we.Comp, p, o.guests)
		if _, has := sequence(o.we.Comp); has || o.seq > 0 {
			setSequence(&o.we.Comp, o.seq)
		}
		body.Exceptions[o.rid] = *o.we
	}

	plan := WritePlan{Added: addresses(added), Removed: len(removed) + len(strangers)}
	if master != nil {
		plan.LastTold = pl.datesTold(in.UID, dates, seq, about)
		if goneSeq > seq {
			until := ends
			if until.IsZero() {
				until = pl.d.Now.AddDate(1, 0, 0)
			}
			plan.LastTold = append(plan.LastTold, store.LastTold{UID: in.UID, Sequence: goneSeq, Until: until})
		}
	}
	for _, g := range guests {
		if !pl.self(g.email) {
			plan.Guests++
		}
	}
	if pl.d.Canonical == nil && len(added)+len(strangers) > 0 {
		plan.Unresolved = pl.unresolved(nil, stored, added, strangers)
	}

	var groups []InviteGroup
	if telling {
		by, err := pl.organizer()
		if err != nil {
			return WritePlan{}, err
		}
		if len(gone) > 0 { // of the meeting as they know it
			groups = append(groups, InviteGroup{Kind: mail.KindCancel, To: addresses(gone),
				Events: []ical.Component{meetingOf(master.stored, by, gone, goneSeq)}})
		}
		if len(updated)+len(invited) > 0 {
			if differ {
				return WritePlan{}, refused(RefuseAttendeeChange, reasonDateGuests)
			}
			answered, err := pl.withAnswers(master, guests, moved)
			if err != nil {
				return WritePlan{}, err
			}
			evs := []ical.Component{meetingOf(ical.TimedExdates(we.Comp), by, answered, seq)}
			for _, o := range dates {
				if o.we == nil {
					continue
				}
				ev, err := pl.dateEvent(master, o, by)
				if err != nil {
					return WritePlan{}, err
				}
				evs = append(evs, ev)
			}
			if len(updated) > 0 {
				groups = append(groups, InviteGroup{Kind: mail.KindUpdate, Update: true, To: addresses(updated), Changed: updatedFields, Events: evs})
			}
			if len(invited) > 0 {
				groups = append(groups, InviteGroup{Kind: mail.KindInvitation, To: addresses(invited), Events: evs})
			}
		}
		apart, err := pl.dateEmails(master, about, by, func(g guest) bool {
			return slices.ContainsFunc(gone, g.is) || slices.ContainsFunc(updated, g.is)
		})
		if err != nil {
			return WritePlan{}, err
		}
		groups = append(groups, apart...)
	}

	// The write is planned whatever is told: one that is refused is refused
	// before anybody is.
	var statuses map[string]int
	if master != nil {
		if statuses, err = pl.statusesOf(master, dates); err != nil {
			return WritePlan{}, err
		}
	}
	pl.meeting, pl.asked, pl.d.Statuses = true, !over, statuses
	write := body
	if len(groups) > 0 {
		setSequence(&we.Comp, seq)
		if master == nil {
			bare := func(we ical.WriteEvent) ical.WriteEvent {
				we.Comp = meetingLines(we.Comp, organizer, nil)
				return we
			}
			write.Master = new(bare(we))
			write.Exceptions = make(map[int64]ical.WriteEvent, len(body.Exceptions))
			for rid, we := range body.Exceptions {
				write.Exceptions[rid] = bare(we)
			}
		}
	}
	p, err := pl.mirror(rows, write)
	if err != nil {
		return WritePlan{}, err
	}
	plan.Created, plan.Notes = p.Created, p.Notes
	if len(groups) == 0 {
		plan.Ops = p.Ops
		return plan, nil
	}
	plan.Invite = &InviteWrite{Groups: groups, Body: body, Ends: ends, Statuses: statuses, Filled: filled}
	if master == nil {
		plan.Invite.Before = p.Ops
		return plan, nil
	}
	by, err := pl.organizer()
	if err != nil {
		return WritePlan{}, err
	}
	if plan.Invite.Before, err = pl.datesBefore(master, dates, by); err != nil {
		return WritePlan{}, err
	}
	for _, o := range dates {
		if o.row != nil && o.we == nil {
			plan.Invite.Deleted = append(plan.Invite.Deleted, o.row.ID)
		}
	}
	plan.Invite.Cancelled = cancelledOf(dates, by)
	return plan, nil
}

// highest is the highest of least, 0 for none.
func highest(least map[int64]int) int {
	out := 0
	for _, seq := range least {
		out = max(out, seq)
	}
	return out
}

// missed reports whether g is one of Defaults.NotTold.
func (pl *planner) missed(g guest) bool {
	return slices.ContainsFunc(pl.d.NotTold, func(email string) bool {
		key, _ := pl.canonical(email)
		return strings.EqualFold(email, g.email) || key == g.key
	})
}

// over is when the meeting c, whose last occurrence ends at ends (zero: no
// end), is over, and whether it is: changing or deleting it then tells
// nobody (design §7.2). An all-day one, whose end is read at midnight UTC,
// is over 12 hours later, when its day is over everywhere.
func (pl *planner) over(ends time.Time, c ical.Component) (time.Time, bool) {
	if ends.IsZero() {
		return ends, false
	}
	if start, ok := c.Get("DTSTART"); ok && len(strings.TrimSpace(start.Value)) == len(time.DateOnly)-2 {
		ends = ends.Add(12 * time.Hour)
	}
	return ends, !ends.After(pl.d.Now)
}

// visibleChanges are ical.VisibleChanges of c over r's stored event,
// normalised as c is (sameButAlarms): a rule another client stored in a form
// pcb rewrites has not changed.
func visibleChanges(r *row, c ical.Component) ([]string, bool) { return changesOf(r.stored, c) }

func changesOf(stored, c ical.Component) ([]string, bool) {
	if as, ok := ical.Normalised(stored); ok {
		stored = as
	}
	return ical.VisibleChanges(stored, c)
}

// fieldsOf is what the update's email says changed, in its order: nothing
// for the conference, which it has no word for.
func fieldsOf(changed []string) []mail.Field {
	var out []mail.Field
	for _, f := range []struct {
		field mail.Field
		names []string
	}{
		{mail.FieldTitle, []string{"SUMMARY"}},
		{mail.FieldTime, []string{"DTSTART", "DTEND", "RRULE"}},
		{mail.FieldLocation, []string{"LOCATION"}},
		{mail.FieldDescription, []string{"DESCRIPTION"}},
	} {
		if slices.ContainsFunc(f.names, func(n string) bool { return slices.Contains(changed, n) }) {
			out = append(out, f.field)
		}
	}
	return out
}

// canonical is email's canonical form, lower-cased; ok is false when
// Defaults.Canonical does not know it, and the lower-case address stands in.
func (pl *planner) canonical(email string) (key string, ok bool) {
	email = strings.ToLower(email)
	if pl.d.Canonical == nil {
		return email, true
	}
	if c := pl.d.Canonical(email); c != "" {
		return strings.ToLower(c), true
	}
	return email, false
}

// self reports whether email is the account's own, in any spelling: Proton
// canonicalises the account's addresses as it does a guest's.
func (pl *planner) self(email string) bool {
	key, _ := pl.canonical(email)
	return pl.mine(email) || pl.mine(key) || slices.ContainsFunc(pl.d.Addresses, func(own string) bool {
		k, _ := pl.canonical(own)
		return k == key
	})
}

// knowsSelf is a fault when an added guest could be the account itself under
// another spelling: its addresses, or the canonical form of one, are not
// known.
func (pl *planner) knowsSelf() error {
	if len(pl.d.Addresses) == 0 {
		return errors.New("planning a write: the account's addresses are unknown")
	}
	for _, own := range pl.d.Addresses {
		if _, known := pl.canonical(own); !known {
			return errors.New("planning a write: the canonical form of an address of the account is unknown")
		}
	}
	return nil
}

// hasGuest reports whether c has an ATTENDEE besides the account.
func (pl *planner) hasGuest(c ical.Component) bool {
	return slices.ContainsFunc(c.Props(), func(p ical.Property) bool {
		return strings.EqualFold(p.Name, "ATTENDEE") && !pl.self(calAddress(p.Value))
	})
}

// withoutSelf is in without the account's own ATTENDEE lines, but for those
// the rows hold: a new exception's are its series'.
func (pl *planner) withoutSelf(master *row, exceptions map[int64]*row, in ical.Incoming) ical.Incoming {
	strip := func(we ical.WriteEvent, r *row) ical.WriteEvent {
		kept := we.Comp.Items[:0:0]
		for _, it := range we.Comp.Items {
			if it.Comp == nil && strings.EqualFold(it.Prop.Name, "ATTENDEE") {
				if r == nil {
					continue
				}
				if _, stored := attendeeLine(r.stored, calAddress(it.Prop.Value)); !stored {
					continue
				}
			}
			kept = append(kept, it)
		}
		we.Comp.Items = kept
		return we
	}
	if in.Master != nil {
		we := strip(*in.Master, master)
		in.Master = &we
	}
	all := make(map[int64]ical.WriteEvent, len(in.Exceptions))
	for rid, we := range in.Exceptions {
		r := exceptions[rid]
		if r == nil {
			r = master
		}
		all[rid] = strip(we, r)
	}
	in.Exceptions = all
	return in
}

// storedGuests are r's ATTENDEE lines, the account's own included.
func (pl *planner) storedGuests(r *row) []guest { return pl.guestsOf(r.stored) }

// guestsOf are c's ATTENDEE lines.
func (pl *planner) guestsOf(c ical.Component) []guest {
	var out []guest
	for _, p := range c.Props() {
		if strings.EqualFold(p.Name, "ATTENDEE") {
			email := calAddress(p.Value)
			key, _ := pl.canonical(email)
			out = append(out, guest{line: p, email: email, key: key})
		}
	}
	return out
}

// guestsAfter are the guests of c, the save of a meeting with the guests
// stored, in c's order, and the stored ones it removes. A guest is known by
// their address, then by its canonical form: a stored one keeps their line,
// an added one named twice counts once, and the account is no guest. uid is
// the event's, for the added guests' tokens.
func (pl *planner) guestsAfter(stored []guest, c ical.Component, uid string) (guests, removed []guest, err error) {
	kept := make([]bool, len(stored))
	for _, p := range c.Props() {
		if !strings.EqualFold(p.Name, "ATTENDEE") {
			continue
		}
		email := calAddress(p.Value)
		key, known := pl.canonical(email)
		i := slices.IndexFunc(stored, func(g guest) bool { return strings.EqualFold(g.email, email) })
		if i < 0 {
			i = slices.IndexFunc(stored, func(g guest) bool { return g.key == key })
		}
		if i >= 0 {
			if !kept[i] {
				kept[i] = true
				guests = append(guests, stored[i])
			}
			continue
		}
		if pl.self(email) || slices.ContainsFunc(guests, func(g guest) bool { return g.key == key }) {
			continue
		}
		if at := strings.LastIndexByte(email, '@'); at < 1 || at == len(email)-1 || strings.ContainsAny(email, " \t<>,;\"") {
			return nil, nil, refused(RefuseAttendeeChange, reasonGuestAddress)
		}
		if !known {
			return nil, nil, errors.New("planning a write: an added guest's canonical address is unknown")
		}
		guests = append(guests, guest{line: addedLine(p, email, mail.AttendeeToken(uid, key)), email: email, key: key, added: true})
	}
	for i, g := range stored {
		if !kept[i] {
			removed = append(removed, g)
		}
	}
	return guests, removed, nil
}

// addedLine is the ATTENDEE line of a guest the client added as p: optional
// when it says so, else required.
func addedLine(p ical.Property, email, token string) ical.Property {
	name, _ := p.Param("CN")
	if strings.TrimSpace(name) == "" {
		name = email
	}
	role, _ := p.Param("ROLE")
	if role = strings.ToUpper(strings.TrimSpace(role)); role != "OPT-PARTICIPANT" {
		role = "REQ-PARTICIPANT"
	}
	out := ical.Property{Name: "ATTENDEE", Value: "mailto:" + email}.
		WithParam("CN", paramValue(name)).WithParam("ROLE", role).WithParam("RSVP", "TRUE").WithParam("X-PM-TOKEN", token)
	if agent := scheduleAgent(p); agent != "" {
		out = out.WithParam("SCHEDULE-AGENT", agent)
	}
	return out
}

// paramValue is v as a parameter's value (RFC 5545 §3.2): no control
// character, no double quote, and quoted when it needs to be.
func paramValue(v string) string {
	v = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case r == '"':
			return '\''
		}
		return r
	}, v)
	if strings.ContainsAny(v, ":;,") {
		return `"` + v + `"`
	}
	return v
}

// organizer is the ORGANIZER of the account's meetings: the calendar's
// address, under its display name.
func (pl *planner) organizer() (ical.Property, error) {
	a := pl.d.Organizer
	if a.Email == "" {
		return ical.Property{}, errors.New("planning a write: the calendar's address is unknown")
	}
	name := a.DisplayName
	if strings.TrimSpace(name) == "" {
		name = a.Email
	}
	return ical.Property{Name: "ORGANIZER", Value: "mailto:" + a.Email}.WithParam("CN", paramValue(name)), nil
}

// split tells the guests who stay from those added.
func split(guests []guest) (stay, added []guest) {
	for _, g := range guests {
		if g.added {
			added = append(added, g)
		} else {
			stay = append(stay, g)
		}
	}
	return stay, added
}

// emailed are those of guests pcb emails, each once: not the account, nor a
// silent one.
func (pl *planner) emailed(guests []guest) []guest {
	var out []guest
	for _, g := range guests {
		if !g.silent() && !pl.self(g.email) && !slices.ContainsFunc(out, g.is) {
			out = append(out, g)
		}
	}
	return out
}

func addresses(guests []guest) []string {
	out := make([]string, len(guests))
	for i, g := range guests {
		out[i] = g.email
	}
	return out
}

// withAnswers are guests with their answers so far on their lines, as an
// email gives them: PARTSTAT from master's statuses, NEEDS-ACTION once the
// meeting moved.
func (pl *planner) withAnswers(master *row, guests []guest, moved bool) ([]guest, error) {
	statuses := map[string]string{} // PARTSTAT by token
	if master != nil {
		list, _, err := master.rowFields()
		if err != nil {
			return nil, err
		}
		for _, a := range list {
			statuses[a.Token], _ = ical.Partstat(a.Status)
		}
	}
	out := slices.Clone(guests)
	for i, g := range out {
		answer := partstatOf(g.line)
		if token, ok := g.line.Param("X-PM-TOKEN"); ok {
			if name := statuses[token]; name != "" {
				answer = name
			}
		}
		if moved {
			answer = "NEEDS-ACTION"
		}
		out[i].line = g.line.WithParam("PARTSTAT", answer)
	}
	return out, nil
}

// meetingOf is meetingLines with SEQUENCE seq.
func meetingOf(c ical.Component, organizer ical.Property, guests []guest, seq int) ical.Component {
	out := meetingLines(c, &organizer, guests)
	setSequence(&out, seq)
	return out
}

// meetingLines is c with this organizer (nil: none) and these guests in
// place of its own.
func meetingLines(c ical.Component, organizer *ical.Property, guests []guest) ical.Component {
	out := withoutLines(c, "ORGANIZER", "ATTENDEE")
	if organizer != nil {
		out.Items = append(out.Items, ical.Item{Prop: *organizer})
	}
	for _, g := range guests {
		out.Items = append(out.Items, ical.Item{Prop: g.line})
	}
	return out
}

// withoutLines is a copy of c without its properties called one of names.
func withoutLines(c ical.Component, names ...string) ical.Component {
	out := c.Clone()
	out.Items = slices.DeleteFunc(out.Items, func(it ical.Item) bool {
		return it.Comp == nil && slices.Contains(names, strings.ToUpper(it.Prop.Name))
	})
	return out
}

// newStatuses are the statuses of c's guests on a new row: no answer yet.
func newStatuses(c ical.Component) events.AttendeeList {
	var out events.AttendeeList
	for _, p := range c.Props() {
		if token, ok := p.Param("X-PM-TOKEN"); ok && strings.EqualFold(p.Name, "ATTENDEE") {
			out = append(out, events.Attendee{Token: token})
		}
	}
	return out
}

// guestFields are what an update of row r to the meeting c sends beside its
// parts: the statuses, from the row's list (the guests removed left out, the
// added ones not answered yet, every answer back to none when the meeting
// moves and its guests are asked again: planner.asked; but for one given since
// they were told, Defaults.Statuses), and the addresses of the guests removed
// and of those added. One of whom a line stays, known by its token, is not
// removed.
func (pl *planner) guestFields(r *row, c ical.Component, list events.AttendeeList) (statuses events.AttendeeList, removed, added []string) {
	stays, gone := map[string]bool{}, map[string]bool{}
	for _, a := range newStatuses(c) {
		stays[a.Token] = true
	}
	for _, p := range r.stored.Props() {
		email := calAddress(p.Value)
		if !strings.EqualFold(p.Name, "ATTENDEE") {
			continue
		}
		token, hasToken := p.Param("X-PM-TOKEN")
		if _, kept := attendeeLine(c, email); kept || token != "" && stays[token] {
			continue
		}
		if hasToken {
			gone[token] = true
		}
		if !pl.self(email) {
			removed = append(removed, email)
		}
	}
	_, moved := visibleChanges(r, c)
	var out events.AttendeeList
	for _, a := range list {
		if gone[a.Token] {
			continue
		}
		if was, known := pl.d.Statuses[answerKey(r.RecurrenceID, a.Token)]; moved && pl.asked && (pl.d.Statuses == nil || known && was == a.Status) {
			a.Status = 0
		}
		out = append(out, a)
	}
	for _, p := range c.Props() {
		email := calAddress(p.Value)
		token, ok := p.Param("X-PM-TOKEN")
		if !ok || !strings.EqualFold(p.Name, "ATTENDEE") {
			continue
		}
		if _, stored := attendeeLine(r.stored, email); stored || slices.ContainsFunc(out, func(o events.Attendee) bool { return o.Token == token }) {
			continue
		}
		// A date made for the save starts with what it recorded; anyone else has
		// not answered.
		out = append(out, events.Attendee{Token: token, Status: pl.d.Statuses[answerKey(r.RecurrenceID, token)]})
		added = append(added, email)
	}
	return out, removed, added
}

// protonGuests are those of the guests added to row r who have a Proton
// address (Defaults.GuestKey), each with the event's key.
func (pl *planner) protonGuests(r *row, added []string) ([]events.AddedAttendee, error) {
	if pl.d.GuestKey == nil {
		return nil, nil
	}
	var out []events.AddedAttendee
	for _, email := range added {
		key := pl.d.GuestKey(email)
		if key == nil {
			continue
		}
		shared, _, err := r.Event.SessionKeys()
		if err != nil {
			return nil, refused(RefuseUntrustedKey, "the event's session key is not proven by a key we hold")
		}
		packet, err := cards.SessionKeyPacket(shared, key)
		if err != nil {
			return nil, err
		}
		out = append(out, events.AddedAttendee{Email: email, AddressKeyPacket: packet})
	}
	return out, nil
}
