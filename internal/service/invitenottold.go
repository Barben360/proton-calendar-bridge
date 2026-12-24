package service

// The guests of a meeting an email did not reach (design 2026-12-20-invites
// §8, "Guests not told"): when they are recorded, served as such, and
// forgotten.

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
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
// journal: nothing of a save given up, which this one replaces, and of the guests
// not told those still on it (stillNotTold), as Proton holds it from now on. The
// calendar's lock is held (w).
func (l *Local) forgetNotTold(ctx context.Context, w *write, uid string) {
	ctx = context.WithoutCancel(ctx)
	log, err := l.invites.Load()
	if err != nil {
		return
	}
	givenUp := func(r store.InviteRun) bool { return r.CalendarID == w.calID && r.UID == uid && !r.GivenUp.IsZero() }
	if slices.ContainsFunc(log.Runs, givenUp) {
		if err := l.updateInvites(ctx, func(log *store.InviteLog) error { endRuns(log, givenUp); return nil }); err != nil {
			w.log.Warn("a save given up, which another replaces, could not be dropped from the journal", "calendar", w.calID)
		}
	}
	if slices.ContainsFunc(log.NotTold, func(n store.NotTold) bool { return n.CalendarID == w.calID && n.UID == uid }) {
		l.stillNotTold(ctx, w, uid, true)
	}
}

// reviewInvites is reviewNotTold for each calendar of the journal that the pass
// that returned res read, or that the account no longer has.
func (l *Local) reviewInvites(ctx context.Context, account string, res SyncResult) {
	list, err := l.invites.NotTold()
	if err != nil {
		return // notTold says so
	}
	done := map[string]bool{}
	for _, c := range res.Calendars {
		done[c.ID] = c.Error != ""
	}
	for _, n := range list {
		if !done[n.CalendarID] {
			done[n.CalendarID] = true
			l.reviewNotTold(ctx, account, n.CalendarID)
		}
	}
}

// reviewNotTold is stillNotTold for the events of calendar calID whose guests an
// email did not reach, once a pass has read what changed in it: somebody may have
// edited them in Proton's web app, which tells the guests itself. It asks Proton
// nothing. An event a save is unfinished of waits for its end.
func (l *Local) reviewNotTold(ctx context.Context, account, calID string) {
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
	for _, r := range log.Runs {
		if r.CalendarID == calID && r.GivenUp.IsZero() {
			seen[r.UID] = true
		}
	}
	for _, n := range log.NotTold {
		if n.CalendarID == calID && !seen[n.UID] {
			seen[n.UID] = true
			l.stillNotTold(ctx, w, n.UID, false)
		}
	}
}

// stillNotTold drops the guests not told of the event uid who are no longer on
// it, those who were to be added and are now, and all of them when it is gone, or
// when what they see of it has changed since (NotTold.Seen): whoever changed it
// told them. ours: pcb just wrote it and told whom it could, so that the others
// are still not told, of what it is now. An event that cannot be read is left as
// it is. The calendar's lock is held (w).
func (l *Local) stillNotTold(ctx context.Context, w *write, uid string, ours bool) {
	st, err := l.read(ctx, w, uid, "")
	var ev eventSeen
	if err == nil && st.live {
		err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
			ev = seenOf(OpenGroup(st.group, k))
			return nil
		})
	}
	if err != nil || st.live && !ev.known {
		if ours || !errors.Is(err, errKeysGone) { // a later pass, with the keys, sees the same
			w.log.Warn("whether the guests an email did not reach were told since cannot be read", "calendar", w.calID)
		}
		return
	}
	// still is n as it stays, and whether it does.
	still := func(n store.NotTold) (store.NotTold, bool) {
		on := containsFold(ev.guests, n.Email)
		if !st.live || on == n.Added {
			return n, false
		}
		if n.Added {
			return n, true
		}
		digest := ev.digest(n.RecurrenceID)
		if ours || n.Seen == "" {
			n.Seen = digest
		}
		return n, n.Seen == digest
	}
	update := func(list []store.NotTold) (out []store.NotTold, changed bool) {
		for _, n := range list {
			if n.CalendarID == w.calID && n.UID == uid {
				now, stays := still(n)
				changed = changed || !stays || now.Seen != n.Seen
				if n = now; !stays {
					continue
				}
			}
			out = append(out, n)
		}
		return out, changed
	}
	list, err := l.invites.NotTold()
	if err == nil {
		if _, changed := update(list); !changed {
			return
		}
		err = l.updateInvites(ctx, func(log *store.InviteLog) error { log.NotTold, _ = update(log.NotTold); return nil })
	}
	if err != nil {
		w.log.Warn("the guests of a meeting who are no longer not told could not be recorded", "calendar", w.calID)
	}
}

// eventSeen is what the guests of an event see of it, as Proton holds it.
type eventSeen struct {
	known  bool     // whether every row could be read
	guests []string // of any row
	series string   // a digest of the series, or the single meeting; "": only dates of it are stored
	dates  map[int64]string
}

// digest is that of the occurrence rid, the series' when it has no row; nil: the
// series.
func (e eventSeen) digest(rid *int64) string {
	if rid != nil {
		if d, ok := e.dates[*rid]; ok {
			return "date " + d
		}
	}
	return "series " + e.series
}

func seenOf(g Group) eventSeen {
	out := eventSeen{known: true, dates: map[int64]string{}}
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
	if log, err := l.invites.Load(); err == nil && len(log.NotTold) == 0 && len(log.Runs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	return l.invites.Update(ctx, func(log *store.InviteLog) error {
		log.NotTold = nil
		endRuns(log, func(r store.InviteRun) bool { return !r.GivenUp.IsZero() })
		return nil
	})
}
