package service

// The rows a sending run makes before its emails (design 2026-12-20-invites
// §8), a new meeting's or the changed dates a save adds to a series: made
// without their guests, for the emails to name, and deleted again when no email
// leaves.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// createRows writes the rows of run its emails name, without their guests
// (before, InviteWrite.Before), and moves run to InviteStepCreated. Without
// before the run was interrupted here: its rows, if there are any, go, as the
// client was never answered and saves again. The error is the client's answer,
// the run ended or, when pcb cannot tell whether the rows exist, kept.
func (l *Local) createRows(ctx context.Context, w *write, run *store.InviteRun, before []events.Op) error {
	if len(before) == 0 {
		return l.nothingSent(ctx, w, run, mail.Result{Cause: errInterrupted})
	}
	stored := cache.Group{UID: run.UID}
	if !run.New {
		st, err := l.read(ctx, w, run.UID, "")
		if err != nil {
			return l.nothingSent(ctx, w, run, mail.Result{Cause: err})
		}
		stored = st.group
	}
	err := l.sendOps(ctx, w, run.UID, stored, before, false)
	if err != nil {
		// Proton may take some operations of a call and refuse another.
		if mayHaveApplied(err) || len(before) > 1 && refusedByProton(err) {
			kept, undo := l.undoCreate(ctx, w, run)
			if undo != nil {
				w.log.Warn("whether a row made to email its guests exists cannot be told yet: it is deleted later", "calendar", w.calID, "cause", inviteCause(undo))
				l.postponeRun(ctx, run, store.InviteStepPrepared)
				return err
			}
			if kept {
				l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationNotSent, run.Emails[0].To, inviteCause(err)+keptDetail(run)))
				err = invitationNotSent(run, true)
			}
		}
		if err := l.removeRun(ctx, run); err != nil {
			w.log.Warn("a meeting's save that failed could not be dropped from the journal", "calendar", w.calID)
		}
		return err
	}
	own, err := l.createdRows(ctx, w, run)
	if err == nil {
		err = l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) { r.Step, r.Created = store.InviteStepCreated, own })
	}
	if err != nil {
		return l.nothingSent(ctx, w, run, mail.Result{Cause: err})
	}
	return nil
}

// createdRows are the rows run just made, all of them: from the cache, else,
// when it could not store them, from Proton.
func (l *Local) createdRows(ctx context.Context, w *write, run *store.InviteRun) (own []store.InviteRow, err error) {
	st, err := l.read(ctx, w, run.UID, "")
	if err == nil {
		own, _, err = l.madeRows(w, st.group, run)
	}
	if err != nil || len(own) == len(run.Stubs) {
		return own, err
	}
	back, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	fresh, _, err := l.refreshRows(back, w, run.UID)
	if err != nil {
		return nil, err
	}
	if own, _, err = l.madeRows(w, fresh, run); err == nil && len(own) != len(run.Stubs) {
		err = notConfirmed()
	}
	return own, err
}

// refusedByProton reports whether a write that ended with err was refused, one
// operation of it at least.
func refusedByProton(err error) bool {
	var r *WriteRefusal
	return errors.As(err, &r) || errors.Is(err, ErrPreconditionFailed)
}

// madeRows are the rows of g that run made and nobody changed since: those of
// Created still under their ETag or, when the create's answer was lost, those
// not there before that hold the parts it signed (Stubs, ruling M4-R37). others:
// g has a row that is neither these nor Known, and is somebody's work on what
// run made. On a new meeting any such row is, and the meeting with it is no
// longer the run's to delete; beside a stored series, one for a date run made.
func (l *Local) madeRows(w *write, g cache.Group, run *store.InviteRun) (own []store.InviteRow, others bool, err error) {
	if len(run.Stubs) == 0 {
		return nil, false, nil
	}
	stubs := make([]events.Body, len(run.Stubs))
	dates := map[int64]bool{}
	for i, raw := range run.Stubs {
		if stubs[i], err = stubOf(raw); err != nil {
			return nil, false, err
		}
		if rid, ok := dateOf(stubs[i]); ok {
			dates[rid] = true
		}
	}
	made := func(r cache.StoredRow, k GroupKeys) bool {
		if len(run.Created) > 0 {
			return slices.Contains(run.Created, store.InviteRow{ID: r.ID, ETag: r.ETag})
		}
		return slices.ContainsFunc(stubs, func(sent events.Body) bool {
			packets := cache.Pin{Shared: sent.SharedKeyPacket, Calendar: sent.CalendarKeyPacket}
			return partsHold(events.Row{ID: r.ID, UID: r.UID, Raw: r.Raw}, sent, packets, k)
		})
	}
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		for _, r := range g.Rows {
			switch {
			case slices.Contains(run.Known, r.ID):
			case made(r, k):
				own = append(own, store.InviteRow{ID: r.ID, ETag: r.ETag})
			case run.New || r.RecurrenceID != nil && dates[*r.RecurrenceID]:
				others = true
			}
		}
		return nil
	})
	return own, others, err
}

// stubOf reads back one of InviteRun.Stubs: what partsHold compares of it.
func stubOf(raw []byte) (events.Body, error) {
	var out events.Body
	if err := json.Unmarshal(raw, &out.WireEvent); err != nil {
		return events.Body{}, errors.New("what a row was made of cannot be read back")
	}
	return out, nil
}

// dateOf is the date of the changed date b makes; ok is false for a master.
func dateOf(b events.Body) (rid int64, ok bool) {
	for _, p := range b.SharedEventContent {
		if p.Type != events.PartSigned {
			continue
		}
		if ev, err := ical.MergeEvent([][]byte{[]byte(p.Data)}); err == nil {
			return ical.RecurrenceID(ev)
		}
	}
	return 0, false
}

// undoCreate deletes the rows run made, as Proton has them now: no error when
// none is left. kept: somebody changed one since. It stays, and with it all of a
// new meeting.
func (l *Local) undoCreate(ctx context.Context, w *write, run *store.InviteRun) (kept bool, err error) {
	if len(run.Stubs) == 0 {
		return false, nil
	}
	back, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	g, _, err := l.refreshRows(back, w, run.UID)
	if err != nil {
		return false, err
	}
	own, others, err := l.madeRows(w, g, run)
	if err != nil || len(own) == 0 || others && run.New {
		return others, err
	}
	var ops []events.Op
	for _, r := range own {
		ops = append(ops, events.Op{Delete: &events.Delete{ID: r.ID}})
	}
	return others, l.sendOps(ctx, w, run.UID, g, ops, len(own) == len(g.Rows))
}

// keptDetail ends the activity's detail of what undoCreate kept.
func keptDetail(run *store.InviteRun) string {
	what := "the meeting"
	if !run.New {
		what = "an occurrence of the meeting"
	}
	return "; " + what + " was changed meanwhile, so it was kept without its guests, who were not invited"
}

// invitationNotSent refuses a save none of whose emails left. kept: what run
// made stays (undoCreate).
func invitationNotSent(run *store.InviteRun, kept bool) error {
	reason := "the email to the guests could not be sent, so the change was not saved"
	switch {
	case kept && run.New:
		reason = "the email to the guests could not be sent, and the meeting was changed meanwhile: it was kept without its guests"
	case kept:
		reason = "the email to the guests could not be sent, and an occurrence was changed meanwhile: it was kept without its guests"
	}
	return answerFailed(&WriteRefusal{Code: RefuseInvitationNotSent, Status: http.StatusBadGateway, Reason: reason},
		"save the change again; pcb's log says why it was not sent")
}

// sharedEventID is Proton's ID, the same for every guest, of the row of g that
// ev, an event of an email of run, stands for: the master's, or the changed
// date's own. An occurrence without a row, cancelled or put back on the rule by
// run, which deletes its row, goes by its series'.
func sharedEventID(run *store.InviteRun, g cache.Group, kind store.InviteEmailKind, ev ical.Component) (string, error) {
	served := func(rid *int64) (found *cache.StoredRow) {
		for i := range g.Rows {
			r := &g.Rows[i]
			same := rid == nil && r.RecurrenceID == nil || rid != nil && r.RecurrenceID != nil && *rid == *r.RecurrenceID
			if same && (found == nil || r.LastEdit >= found.LastEdit) { // the one the render serves
				found = r
			}
		}
		return found
	}
	var found *cache.StoredRow
	if rid, ok := ical.RecurrenceID(ev); !ok {
		found = served(nil)
	} else {
		found = served(&rid)
		cancelled := kind == store.InviteEmailCancel
		if found == nil && cancelled || found != nil && !cancelled && slices.Contains(run.Deleted, found.ID) {
			found = served(nil)
		}
	}
	var f struct{ SharedEventID string }
	if found == nil || json.Unmarshal(found.Raw, &f) != nil || f.SharedEventID == "" {
		return "", errors.New("the event the email is about has no row")
	}
	return f.SharedEventID, nil
}

// needsKeys reports whether run's write asks for the keys of e's guests: those
// invited are new to every row, those who stay to a date run made, and the
// occurrence run cancels is written for the Proton guests among them.
func needsKeys(run *store.InviteRun, e store.InviteEmail) bool {
	switch {
	case e.Kind == store.InviteEmailInvitation:
		return true
	case e.Kind == store.InviteEmailCancel && e.RecurrenceID == nil: // removed
		return false
	}
	return run.Cancelled != nil || !run.New && len(run.Stubs) > 0
}
