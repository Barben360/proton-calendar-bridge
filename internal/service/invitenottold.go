package service

// The guests of a meeting an email did not reach (design 2026-12-20-invites
// §8, "Guests not told"): when they are recorded, served as such, and
// forgotten.

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// countOutcomes records in log what the emails of run settled since the last
// time leave of their guests, once one has left: told, no longer NotTold; a
// stay's update that did not leave, or the cancellation of one occurrence,
// NotTold; an invitation that did not, the
// same, its guests left out of the meeting (dropped), by another write when it
// was made with them already. Nobody is added once the switch is off: turning
// it off has dropped them all already (dropNotTold). The journal's lock is held.
func (l *Local) countOutcomes(run *store.InviteRun, log *store.InviteLog) {
	if !anyLeft(run) {
		return
	}
	for i := range run.Emails {
		e := &run.Emails[i]
		if e.Counted || !settled(*e) {
			continue
		}
		e.Counted = true
		log.NotTold = slices.DeleteFunc(log.NotTold, func(n store.NotTold) bool {
			return n.CalendarID == run.CalendarID && n.UID == run.UID && containsFold(e.To, n.Email) &&
				(e.RecurrenceID == nil || n.RecurrenceID != nil && *n.RecurrenceID == *e.RecurrenceID)
		})
		out := e.Kind == store.InviteEmailCancel && e.RecurrenceID == nil // no guest any more
		if e.Outcome == store.InviteOutcomeSent || out || l.invitesOff() {
			continue
		}
		rid, ends := e.RecurrenceID, run.Ends
		if e.Kind == store.InviteEmailCancel {
			rid = nil // the occurrence is gone: the series says who was not told
		}
		if !e.Ends.IsZero() {
			ends = e.Ends
		}
		for _, email := range e.To {
			log.NotTold = append(log.NotTold, store.NotTold{CalendarID: run.CalendarID, UID: run.UID, Title: run.Title, Email: email,
				RecurrenceID: rid, Added: e.Kind == store.InviteEmailInvitation, Since: l.o.Now(), Ends: ends})
		}
	}
}

// notTold are the guests an email did not reach in calendar calID, those who
// could not be invited too: nil unless invites, the switch as the request sees
// it (Local.switches), is on. A journal that cannot be opened counts as nobody.
func (l *Local) notTold(calID string, invites bool) []store.NotTold {
	if !invites {
		return nil
	}
	list, err := l.invites.NotTold()
	if err != nil {
		l.log().Warn("the journal of invitations cannot be opened, so no guest is shown as not told", "reason", keyCause(err))
	}
	var out []store.NotTold
	for _, n := range list {
		if n.CalendarID == calID {
			out = append(out, n)
		}
	}
	return out
}

// forgetNotTold is what a write of the event uid that landed leaves of its
// journal, as Proton holds it from now on: the guests not told who are still on it,
// and those a save given up reached whom no email of by told since (nil: the write
// emailed nobody). The calendar's lock is held (w).
func (l *Local) forgetNotTold(ctx context.Context, w *write, uid string, by *store.InviteRun) {
	l.reviewEvent(context.WithoutCancel(ctx), w, uid, reviewed{ours: true, by: by})
}

// reviewInvites settles, once a pass that returned res has read what changed, who
// is still not told of each calendar of the journal, and whom the saves given up
// reached (reviewCalendar); and has inviteLoop finish at once what only waited for
// Proton to be reached (retryOffline).
func (l *Local) reviewInvites(ctx context.Context, account string, res SyncResult) {
	log, err := l.invites.Load()
	if err != nil {
		return // notTold and nextInvite say so
	}
	read := map[string]bool{} // whether the pass read it; none: the account no longer has it
	for _, c := range res.Calendars {
		read[c.ID] = c.Error == ""
	}
	done := map[string]bool{}
	review := func(calID string) {
		if ok, has := read[calID]; !done[calID] && (ok || !has) {
			done[calID] = true
			l.reviewCalendar(ctx, account, calID, !has)
		}
	}
	for _, n := range log.NotTold {
		review(n.CalendarID)
	}
	for _, r := range log.Runs {
		if !r.GivenUp.IsZero() {
			review(r.CalendarID)
		}
	}
	if len(res.Calendars) == 0 || anySynced(res) {
		l.retryOffline(log)
	}
}

// reviewCalendar is reviewEvent for the events of calendar calID that the journal
// tells of: somebody may have edited them in Proton's web app, which tells the
// guests itself. gone: the account no longer has the calendar. It asks Proton
// nothing. An event a save is unfinished of waits for its end.
func (l *Local) reviewCalendar(ctx context.Context, account, calID string, gone bool) {
	unlock, err := l.cals.lock(ctx, calID, nil)
	if err != nil {
		return
	}
	defer unlock()
	log, err := l.invites.Load()
	if err != nil {
		return
	}
	w := &write{calID: calID, account: account, log: l.serveLog()}
	seen := map[string]bool{}
	var uids []string
	for _, r := range log.Runs {
		if r.CalendarID != calID {
			continue
		}
		if r.GivenUp.IsZero() {
			seen[r.UID] = true
		} else {
			uids = append(uids, r.UID)
		}
	}
	for _, n := range log.NotTold {
		if n.CalendarID == calID {
			uids = append(uids, n.UID)
		}
	}
	for _, uid := range uids {
		if !seen[uid] {
			seen[uid] = true
			l.reviewEvent(ctx, w, uid, reviewed{gone: gone})
		}
	}
}

// reviewed is why an event is reviewed: pcb just wrote it (ours), its guests told
// by the run by (nil: nobody was), or a pass read it, or found its calendar gone.
type reviewed struct {
	ours, gone bool
	by         *store.InviteRun
}

// reviewEvent drops from the journal the guests not told of the event uid who are
// no longer on it, those who were to be added and are now, and all of them when it
// is gone, or when what they see of it has changed since (NotTold.Seen): whoever
// changed it told them. When pcb did (reviewed.ours), it told whom it could, so that
// the others are still not told, of what it is now. The guests a save given up
// reached go alike (reviewGivenUp), and the save with the last of them. An event
// that cannot be read is left as it is; one pcb just wrote is then known at the
// next pass. The calendar's lock is held (w).
func (l *Local) reviewEvent(ctx context.Context, w *write, uid string, why reviewed) {
	log, err := l.invites.Load()
	untold := func(n store.NotTold) bool { return n.CalendarID == w.calID && n.UID == uid }
	givenUp := func(r store.InviteRun) bool { return givenUpOf(r, w.calID, uid) }
	if err != nil || !slices.ContainsFunc(log.NotTold, untold) && !slices.ContainsFunc(log.Runs, givenUp) {
		return
	}
	ev := eventSeen{gone: why.gone}
	if !why.gone && (!why.ours || !w.unstored) { // else the cache holds what it was
		ev, err = l.seenNow(ctx, w.calID, uid)
	}
	if err != nil || !ev.gone && !ev.known && !w.unstored {
		if why.ours || !errors.Is(err, errKeysGone) { // a later pass, with the keys, sees the same
			w.log.Warn("whether the guests an email did not reach were told since cannot be read", "calendar", w.calID)
		}
		if !why.ours {
			return
		}
	}
	var entries []store.ActivityEntry
	update := func(log *store.InviteLog) (changed bool) {
		entries = nil
		var list []store.NotTold
		for _, n := range log.NotTold {
			if untold(n) {
				now, stays := stillNotTold(n, ev, why.ours)
				changed = changed || !stays || now.Seen != n.Seen
				if n = now; !stays {
					continue
				}
			}
			list = append(list, n)
		}
		log.NotTold = list
		over := map[string]bool{}
		log.Runs = slices.Clone(log.Runs)
		for i, r := range log.Runs {
			if !givenUp(r) {
				continue
			}
			if why.by != nil { // one its email did not reach is named as not told
				r.Reached = slices.DeleteFunc(slices.Clone(r.Reached), func(g store.Reached) bool {
					return slices.ContainsFunc(list, func(n store.NotTold) bool { return untold(n) && !n.Added && sameGuest(g, n.Email, ev.tokens) })
				})
			}
			now, stays, strangers := reviewGivenUp(r, ev, why.ours, why.by)
			if len(strangers) > 0 {
				entries = append(entries, l.inviteEntry(r.Title, store.ActivityInvitationNotRecorded, strangers, notOnMeeting))
			}
			over[r.ID] = !stays
			changed = changed || !stays || now.Seen != log.Runs[i].Seen || !slices.Equal(now.Reached, log.Runs[i].Reached)
			log.Runs[i] = now
		}
		endRuns(log, func(r store.InviteRun) bool { return over[r.ID] })
		return changed
	}
	if !update(&log) {
		return
	}
	if err := l.updateInvites(ctx, func(log *store.InviteLog) error { update(log); return nil }); err != nil {
		w.log.Warn("the guests of a meeting who are no longer not told could not be recorded", "calendar", w.calID)
		return
	}
	l.noteInvites(ctx, w.calID, entries...)
}

// stillNotTold is n as it stays once its meeting is what ev says, and whether it
// does (reviewEvent).
func stillNotTold(n store.NotTold, ev eventSeen, ours bool) (store.NotTold, bool) {
	switch {
	case ev.gone:
		return n, false
	case !ev.known:
		n.Seen = ""
		return n, true
	case containsFold(ev.guests, n.Email) == n.Added:
		return n, false
	case n.Added:
		return n, true
	}
	digest := ev.digest(n.RecurrenceID)
	if ours || !seenKnown(n.Seen) {
		n.Seen = digest
	}
	return n, n.Seen == digest
}

// eventSeen is what the guests of an event see of it, as Proton holds it.
type eventSeen struct {
	gone   bool              // it is no more
	known  bool              // whether every row could be read
	guests []string          // of any row
	tokens map[string]string // the X-PM-TOKEN of each, by lower-case address
	series string            // a digest of the series, or the single meeting; "": only dates of it are stored
	dates  map[int64]string
}

// seenVersion begins every eventSeen.digest: another way to make one takes
// another version, so that none is taken for a change.
const seenVersion = "1 "

// seenKnown reports whether seen, as recorded, can be compared to a digest.
func seenKnown(seen string) bool { return strings.HasPrefix(seen, seenVersion) }

// digest is that of the occurrence rid, the series' when it has no row; nil: the
// series. "" when e is not known.
func (e eventSeen) digest(rid *int64) string {
	if !e.known {
		return ""
	}
	if rid != nil {
		if d, ok := e.dates[*rid]; ok {
			return seenVersion + "date " + d
		}
	}
	return seenVersion + "series " + e.series
}

func seenOf(g Group) eventSeen {
	out := eventSeen{known: true, dates: map[int64]string{}, tokens: map[string]string{}}
	for _, r := range g.Rows {
		ev, err := ical.MergeEvent(texts(r.Event.Parts))
		if r.Placeholder || err != nil {
			return eventSeen{}
		}
		for _, p := range ev.Props() {
			if strings.EqualFold(p.Name, "ATTENDEE") {
				out.guests = append(out.guests, calAddress(p.Value))
			}
		}
		maps.Copy(out.tokens, guestTokens(ev))
		if as, ok := ical.Normalised(ev); ok {
			ev = as
		}
		// Rows of one date are all of it, in the group's order.
		if rid, ok := ical.RecurrenceID(ev); ok {
			out.dates[rid] += ical.VisibleDigest(ev)
		} else {
			out.series += ical.VisibleDigest(ev)
		}
	}
	return out
}

// invitesOff reports whether the invites switch is off; a state.json that does
// not tell is not.
func (l *Local) invitesOff() bool {
	st, err := store.LoadState(l.o.Dirs.State)
	return err == nil && !st.InvitesOn()
}

// dropNotTold forgets every guest not told and every save given up: the switch is
// off, and state.json says so already. It does not wait for a save that sends its emails: what
// that one writes of its guests before is dropped here, under the journal's
// lock, and it adds nobody after (countOutcomes).
func (l *Local) dropNotTold(ctx context.Context) error {
	givenUp := func(r store.InviteRun) bool { return !r.GivenUp.IsZero() }
	if log, err := l.invites.Load(); err == nil && len(log.NotTold) == 0 && len(log.Runs) == 0 {
		return nil
	}
	if l.dropHook != nil {
		l.dropHook()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	err := l.invites.Update(ctx, func(log *store.InviteLog) error {
		if len(log.NotTold) == 0 && !slices.ContainsFunc(log.Runs, givenUp) {
			return errNothingToDrop
		}
		log.NotTold = nil
		endRuns(log, givenUp)
		return nil
	})
	if errors.Is(err, errNothingToDrop) {
		return nil
	}
	return err
}

// errNothingToDrop leaves the journal unwritten: a save in progress may add to it,
// so only its lock tells (dropNotTold).
var errNothingToDrop = errors.New("nobody to forget")
