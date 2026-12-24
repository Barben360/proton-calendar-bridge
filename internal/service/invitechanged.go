package service

// A meeting that somebody changed in Proton between the emails of a save and its
// write: Proton's web app tells the guests of such a change itself. Whichever of
// the two is newer for them stays, as their calendars go by SEQUENCE, and the
// activity says so.

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// overtakenError: the meeting of a run holds, in Proton, a change as new for its
// guests as what the run told them. The run writes nothing.
type overtakenError struct{ now eventSeen }

func (overtakenError) Error() string {
	return "the meeting was changed in Proton since, and pcb leaves it as it is there"
}

const (
	replacedDetail = "pcb replaced a change made in Proton since: what the guests were told is newer for them"
	strayedDetail  = "; they were added there and are no longer on the meeting"
)

// seenRow is r, a row of a group, as its guests see it, and its event; ok is false
// when it cannot be read whole.
func seenRow(r *GroupRow) (out store.SeenRow, ev ical.Component, ok bool) {
	ev, err := ical.MergeEvent(texts(r.Event.Parts))
	if ok = err == nil && !r.Placeholder && r.Event.SkippedParts == 0; ok {
		out = seenAs(ev)
	}
	out.ID, out.RecurrenceID = r.ID, r.RecurrenceID
	return out, ev, ok
}

// seenAs is what its guests see of ev: what ical.VisibleChanges compares, the dates
// it excludes, and one another.
func seenAs(ev ical.Component) store.SeenRow {
	var out store.SeenRow
	out.Sequence, _ = sequence(ev)
	for _, p := range attendees(ev) {
		out.Guests = append(out.Guests, guestID(p))
	}
	if as, ok := ical.Normalised(ev); ok {
		ev = as
	}
	out.Sees, out.Exdates = ical.VisibleDigest(ev), ical.Exdates(ical.TimedExdates(ev))
	return out
}

// attendees are ev's ATTENDEE lines.
func attendees(ev ical.Component) []ical.Property {
	return slices.DeleteFunc(ev.Props(), func(p ical.Property) bool { return !strings.EqualFold(p.Name, "ATTENDEE") })
}

// guestID is what tells the guest of an ATTENDEE line from another: their
// X-PM-TOKEN, or their address when it has none.
func guestID(p ical.Property) string {
	if token, _ := p.Param("X-PM-TOKEN"); token != "" {
		return token
	}
	return strings.ToLower(calAddress(p.Value))
}

// seenRows is seenRow for each row of g: one that cannot be read has no Sees.
func seenRows(g Group) []store.SeenRow {
	out := make([]store.SeenRow, len(g.Rows))
	for i := range g.Rows {
		out[i], _, _ = seenRow(&g.Rows[i])
	}
	return out
}

// plannedOn has i say what the guests see of g, the rows it is planned on, and how
// the account stands on a row: its addresses, and its tokens, one for all the
// spellings of an address.
func (pl *planner) plannedOn(i *InviteWrite, g Group) {
	i.Planned = seenRows(g)
	for _, own := range pl.d.Addresses {
		key, _ := pl.canonical(own)
		i.Own = append(i.Own, strings.ToLower(own), mail.AttendeeToken(g.UID, key))
	}
	for r := range g.Rows {
		_, ev, _ := seenRow(&g.Rows[r])
		for _, p := range attendees(ev) {
			if id := guestID(p); pl.self(calAddress(p.Value)) && !slices.Contains(i.Own, id) {
				i.Own = append(i.Own, id)
			}
		}
	}
}

func sameSeen(a, b *store.SeenRow) bool {
	return a.Sees == b.Sees && slices.Equal(a.Exdates, b.Exdates)
}

// changedInProton compares g, the rows Proton holds, with those run was planned on
// and with body, what it writes (zero: it deletes them all). The rows made for the
// run, and an earlier write of it whose answer was lost, are nobody else's change.
//
// newer: a row was changed at the SEQUENCE the emails of run say of it, or above, or
// they say nothing of it. older: every change is below, and the write replaces it;
// strayed are the guests added so, whom it takes off again. A date made in Proton
// that run says nothing of stays beside the write (PlanTold), and is no change of
// it. Nor is a row that cannot be read known for one. A change of a row without
// guests is older, whatever its SEQUENCE: Proton's web app told nobody of it. Not
// when it took them off: they were told so.
func changedInProton(run *store.InviteRun, g Group, body ical.Incoming) (newer, older bool, strayed []string) {
	known := slices.Collect(maps.Values(run.Tokens)) // the guests of the run's making, or there before
	for _, p := range run.Planned {
		known = append(known, p.Guests...)
	}
	var series *store.SeenRow // of body
	dates := map[int64]*store.SeenRow{}
	if body.Master != nil {
		series = new(seenAs(body.Master.Comp))
		known = append(known, series.Guests...)
	}
	for rid, we := range body.Exceptions {
		dates[rid] = new(seenAs(we.Comp))
		known = append(known, dates[rid].Guests...)
	}
	own := func(id string) bool { return slices.Contains(run.Own, id) }
	isGuest := func(p ical.Property) bool { return !own(guestID(p)) && !own(strings.ToLower(calAddress(p.Value))) }
	ofSeries, ofDates := saidOf(run)
	above := func(rid *int64, seq int) bool {
		if rid != nil {
			if said, ok := ofDates[*rid]; ok {
				return seq >= said
			}
		}
		return ofSeries == nil || seq >= *ofSeries
	}
	seriesNow := 0
	for i := range g.Rows {
		now, ev, ok := seenRow(&g.Rows[i])
		if !ok {
			continue
		}
		writes, rid := series, now.RecurrenceID
		if rid == nil {
			seriesNow = now.Sequence
		} else {
			writes = dates[*rid]
		}
		var was *store.SeenRow
		if j := slices.IndexFunc(run.Planned, func(p store.SeenRow) bool { return p.ID == now.ID }); j >= 0 {
			was = &run.Planned[j]
		}
		if run.Body != nil && was == nil && writes == nil { // a date made there
			said, ok := ofDates[*rid]
			newer = newer || ok && now.Sequence >= said
			continue
		}
		var gained []string
		for _, p := range attendees(ev) {
			if email := calAddress(p.Value); isGuest(p) && !slices.Contains(known, guestID(p)) && !containsFold(strayed, email) {
				gained = append(gained, email)
			}
		}
		lost := was != nil && writes != nil && slices.ContainsFunc(was.Guests, func(id string) bool {
			return slices.Contains(writes.Guests, id) && !slices.Contains(now.Guests, id)
		})
		same := was != nil && (was.Sees == "" || sameSeen(was, &now)) || writes != nil && sameSeen(writes, &now)
		if same && !lost && len(gained) == 0 {
			continue
		}
		told := slices.ContainsFunc(attendees(ev), isGuest) || was != nil && slices.ContainsFunc(was.Guests, func(id string) bool { return !own(id) })
		newer, older = newer || told && above(rid, now.Sequence), true
		strayed = append(strayed, gained...)
	}
	for _, p := range run.Planned { // a date deleted there: a delete does not mind
		if run.Body == nil || slices.Contains(run.Deleted, p.ID) || slices.ContainsFunc(g.Rows, func(r GroupRow) bool { return r.ID == p.ID }) {
			continue
		}
		newer, older = newer || above(p.RecurrenceID, seriesNow), true
	}
	return newer, older && !newer, strayed
}

// saidOf are the SEQUENCEs that the emails of run which left, or may have, say of
// the series (nil: nothing) and of each date by itself. That a guest is off the
// meeting says nothing of it to the others.
func saidOf(run *store.InviteRun) (series *int, dates map[int64]int) {
	dates = map[int64]int{}
	for _, last := range saidBy(run, func(e store.InviteEmail) bool {
		return run.Body == nil || e.Kind != store.InviteEmailCancel || e.RecurrenceID != nil
	}) {
		if last.RecurrenceID == nil {
			series = &last.Sequence
		} else {
			dates[*last.RecurrenceID] = last.Sequence
		}
	}
	return series, dates
}

// endOvertaken ends run, whose write is not made: its meeting, as now has it, holds
// a change as new for its guests, whom Proton's web app told of it. The activity
// names those run invited who are not on it, and the numbers its emails say are kept:
// whatever is said next is above.
func (l *Local) endOvertaken(ctx context.Context, w *write, run *store.InviteRun, now eventSeen) {
	w.log.Warn("the save of a meeting ends: it was changed in Proton since its guests were told", "calendar", w.calID, "delete", run.Body == nil)
	var out []string
	for _, e := range run.Emails {
		if e.Kind != store.InviteEmailInvitation || e.Outcome != store.InviteOutcomeSent && !unsettled(e) {
			continue
		}
		for _, email := range e.To {
			if !now.has(store.Reached{Email: email, Token: run.Tokens[strings.ToLower(email)]}) && !containsFold(out, email) {
				out = append(out, email)
			}
		}
	}
	detail := overtakenError{}.Error()
	if len(out) > 0 {
		detail += "; " + notOnMeeting
	}
	l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationNotRecorded, out, detail)) // before it goes: nothing would say it after
	err := l.updateInvites(ctx, func(log *store.InviteLog) error {
		last := *run
		last.Emails = slices.Clone(run.Emails)
		l.countOutcomes(&last, log)
		keepCancelled(&last, log)
		log.LastTold = append(log.LastTold, toldBy(&last)...)
		endRuns(log, func(r store.InviteRun) bool { return r.ID == run.ID })
		log.NotTold = slices.DeleteFunc(log.NotTold, func(n store.NotTold) bool { // told since, there
			return n.CalendarID == run.CalendarID && n.UID == run.UID && !n.Added
		})
		return nil
	})
	if err != nil {
		w.log.Warn("a meeting's save that is over could not be dropped from the journal", "calendar", w.calID)
	}
	l.reviewEvent(context.WithoutCancel(ctx), w, run.UID, reviewed{by: run})
}

// sayReplaced tells the activity, once run is written, that it replaced a change
// made in Proton (changedInProton).
func (l *Local) sayReplaced(ctx context.Context, run *store.InviteRun) {
	if !run.Replaced {
		return
	}
	detail := replacedDetail
	if len(run.Strayed) > 0 {
		detail += strayedDetail
	}
	l.noteInvites(ctx, run.CalendarID, l.inviteEntry(run.Title, store.ActivityProtonChangeReplaced, run.Strayed, detail))
	run.Replaced, run.Strayed = false, nil
}
