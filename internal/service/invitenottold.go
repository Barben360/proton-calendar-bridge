package service

// The guests of a meeting an email did not reach (design 2026-12-20-invites
// §8, "Guests not told"): when they are recorded, served as such, and
// forgotten.

import (
	"context"
	"slices"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// countOutcomes records in log what the emails of run settled since the last
// time leave of their guests, once one has left: told, no longer NotTold; a
// stay's update that did not leave, NotTold; an invitation that did not, the
// same, its guests left out of the meeting (dropped), by another write when it
// was made with them already.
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
		if e.Outcome == store.InviteOutcomeSent || e.Kind == store.InviteEmailCancel {
			continue
		}
		for _, email := range e.To {
			log.NotTold = append(log.NotTold, store.NotTold{CalendarID: run.CalendarID, UID: run.UID, Title: run.Title, Email: email,
				RecurrenceID: e.RecurrenceID, Added: e.Kind == store.InviteEmailInvitation, Since: l.o.Now(), Ends: run.Ends})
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

// forgetNotTold drops the guests not told of the event uid who are no longer on
// it, all of them when it is gone, after a write of it. The calendar's lock is
// held (w).
func (l *Local) forgetNotTold(ctx context.Context, w *write, uid string) {
	ctx = context.WithoutCancel(ctx)
	of := func(n store.NotTold) bool { return n.CalendarID == w.calID && n.UID == uid }
	if list, err := l.invites.NotTold(); err != nil || !slices.ContainsFunc(list, of) {
		return
	}
	st, err := l.read(ctx, w, uid, "")
	var guests []string
	known := true // whether the rows tell their guests
	if err == nil && st.live {
		err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
			for _, r := range OpenGroup(st.group, k).Rows {
				ev, err := ical.MergeEvent(texts(r.Event.Parts))
				if r.Placeholder || err != nil {
					known = false
					continue
				}
				for _, p := range ev.Props() {
					if strings.EqualFold(p.Name, "ATTENDEE") {
						guests = append(guests, calAddress(p.Value))
					}
				}
			}
			return nil
		})
	}
	if err == nil && known {
		err = l.updateInvites(ctx, func(log *store.InviteLog) error {
			log.NotTold = slices.DeleteFunc(log.NotTold, func(n store.NotTold) bool {
				return of(n) && (!st.live || !n.Added && !containsFold(guests, n.Email))
			})
			return nil
		})
	}
	if err != nil {
		w.log.Warn("the guests a meeting no longer has could not be dropped from those not told", "calendar", w.calID)
	}
}

// dropNotTold forgets every guest not told: the switch is off.
func (l *Local) dropNotTold(ctx context.Context) error {
	if list, err := l.invites.NotTold(); err == nil && len(list) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	return l.invites.Update(ctx, func(log *store.InviteLog) error { log.NotTold = nil; return nil })
}
