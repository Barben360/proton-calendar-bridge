package service

// The sending run of a meeting's save (design 2026-12-20-invites §8): the
// emails to its guests, then the write. Each step is in the journal
// (invites.sealed) before it is made, so that a run left at any of them can be
// taken up from the journal alone.
//
// The rule it serves: an email is sent at most once, and once one has surely
// left Proton is written; before that nothing is, and a row made for the
// occasion is deleted again.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// inviteSend bounds the emails of one save, all together. What a send cut
// short still needs (the read back of its draft, or its delete) comes on top,
// within readBackTimeout.
const inviteSend = 90 * time.Second

// draftTries is how many drafts a run taken up asks for without Proton saying
// whether it made them (InviteRun.Unanswered).
const draftTries = 4

// The causes a run ends for, beside those of its calls.
var (
	// errMeetingGone: the meeting was deleted in Proton after its guests were
	// told; it is never made again.
	errMeetingGone = errors.New("the meeting is no longer in Proton")
	// errInterrupted: pcb stopped while it made the meeting, before any email.
	errInterrupted = errors.New("pcb stopped before the guests were emailed")
	// errMeetingChanged: a meeting made to invite its guests was changed
	// before any email left.
	errMeetingChanged = errors.New("the meeting was changed before its guests were emailed")
	// errMeetingOver: nobody is told of a meeting that is over (design §7.2).
	errMeetingOver = errors.New("the meeting is over")
)

// newInviteRun is the record of t's run, nothing called yet.
func (l *Local) newInviteRun(t telling) (*store.InviteRun, error) {
	p := t.plan.Invite
	now := l.o.Now()
	run := &store.InviteRun{
		ID: rand.Text(), CalendarID: t.w.calID, UID: t.uid, Name: t.name,
		New: t.plan.Created, Statuses: p.Statuses, Skipped: t.skipped, Known: storedIDs(t.state.group),
		Started: now, NextTry: now.Add(answerBackoff(0)), Ends: p.Ends,
	}
	if run.New {
		if len(p.Before) != 1 || p.Before[0].Create == nil {
			return nil, planFault()
		}
		var err error
		if run.Stub, err = json.Marshal(*p.Before[0].Create); err != nil {
			return nil, planFault()
		}
	}
	if !p.Delete {
		run.Body = p.Body.Bytes()
		if _, err := ical.ParseJournalled(run.Body); err != nil { // else it could never be written
			return nil, planFault()
		}
	}
	for _, g := range p.Groups {
		e := store.InviteEmail{Kind: emailKinds[g.Kind], To: g.To, RecurrenceID: g.RecurrenceID, Events: calendarOf(g.Events)}
		for _, f := range g.Changed {
			e.Changed = append(e.Changed, string(f))
		}
		run.Emails = append(run.Emails, e)
		organizer, _ := g.Events[0].Get("ORGANIZER")
		run.From, run.Title = calAddress(organizer.Value), titleOf(g.Events[0])
	}
	return run, nil
}

var emailKinds = map[mail.InviteKind]store.InviteEmailKind{
	mail.KindCancel: store.InviteEmailCancel, mail.KindUpdate: store.InviteEmailUpdate, mail.KindInvitation: store.InviteEmailInvitation,
}

// calendarOf is evs in one VCALENDAR, and eventsOf reads them back.
func calendarOf(evs []ical.Component) []byte {
	cal := ical.Component{Name: "VCALENDAR"}
	for i := range evs {
		cal.Items = append(cal.Items, ical.Item{Comp: &evs[i]})
	}
	return cal.Bytes()
}

func eventsOf(raw []byte) ([]ical.Component, error) {
	cals, err := ical.Parse(raw)
	if err != nil || len(cals) != 1 {
		return nil, errors.New("the events of an email cannot be read back")
	}
	var out []ical.Component
	for _, it := range cals[0].Items {
		if it.Comp != nil {
			out = append(out, *it.Comp)
		}
	}
	return out, nil
}

// runInvite takes run from its step to its end: a new run (Step "") from the
// journal's first record, one left in the journal from where it stopped. p is
// needed by a new run alone, book may be empty for another: what it lacks is
// looked up. The account's turn (answerMu) and the calendar's lock (w) are
// held.
//
// It is detached from its caller: a client that hangs up stops nothing. Its
// error is the client's answer (design §8):
//
//   - nil once an email left, whatever became of the others and of the write:
//     what is unsettled stays in the journal, with its next try;
//   - RefuseInvitationNotSent when the first email did not leave: nothing else
//     is sent or written, and the run is over;
//   - RefuseInvitationOutcomeUnknown when pcb cannot tell, or cannot record
//     that none left: nothing else is sent or written until it can, and the run
//     stays;
//   - that of the meeting's create, before any email, or of the first record.
//
// A run left in the journal has one more: what kept Proton from being asked
// (takeUp, notCalled). Nothing was decided then, whether or not an email had
// left, and the run stays at its step with its next try.
func (l *Local) runInvite(ctx context.Context, w *write, run *store.InviteRun, p InviteWrite, book guestBook) error {
	ctx = WithAccountURL(context.WithoutCancel(ctx))
	again, err := l.takeUp(ctx, w, run)
	if err != nil {
		l.postponeRun(ctx, run, run.Step)
		return err
	}
	if run.Step == "" {
		run.Step = store.InviteStepPrepared
		err := l.updateInvites(ctx, func(log *store.InviteLog) error { log.Runs = append(log.Runs, *run); return nil })
		if err != nil {
			return err
		}
	}
	if run.Step == store.InviteStepPrepared && run.New {
		if err := l.createMeeting(ctx, w, run, p.Before); err != nil {
			return err
		}
	}
	if run.Step == store.InviteStepPrepared || run.Step == store.InviteStepCreated {
		err := again.stop(false)
		if err == nil {
			err = l.composeEmails(ctx, w, run)
		}
		if again.on && errors.Is(err, errNotTried) {
			l.postponeRun(ctx, run, run.Step)
			return err
		}
		if err != nil {
			return l.nothingSent(ctx, w, run, mail.Result{Cause: err})
		}
	}
	if run.Step == store.InviteStepSending {
		if err := l.sendEmails(ctx, w, run, &book, again); err != nil {
			return err
		}
	}
	if run.Step == store.InviteStepWritten {
		l.resolveLate(ctx, w, run)
	}
	if run.Step == store.InviteStepTold {
		l.recordInvited(ctx, w, run, book)
	}
	return nil
}

// takenUp is what a run left in the journal finds; the zero value is a save's.
type takenUp struct {
	on            bool
	gone, changed bool // its meeting; changed: one made for the occasion
	over          bool
	drafts        error // why no draft is asked for any more (draftTries)
}

// stop is why an email whose send was never called is given up: its meeting is
// over, or gone (whose delete is told all the same), or, before any left, is no
// longer the one pcb made, or Proton makes no drafts. nil: it is sent.
func (t takenUp) stop(left bool) error {
	switch {
	case t.over:
		return errMeetingOver
	case t.gone:
		return errMeetingGone
	case t.changed && !left:
		return errMeetingChanged
	}
	return t.drafts
}

// takeUp reads the meeting of run again before an email of it is sent, when run
// was left in the journal: hours may have passed. An error is Proton that could
// not be asked: nothing is decided.
func (l *Local) takeUp(ctx context.Context, w *write, run *store.InviteRun) (takenUp, error) {
	if run.Step == "" {
		return takenUp{}, nil
	}
	t := takenUp{on: true, over: !run.Ends.IsZero() && !l.o.Now().Before(run.Ends)}
	switch run.Step {
	case store.InviteStepPrepared:
		if run.New { // it is undone, never sent
			return t, nil
		}
	case store.InviteStepCreated, store.InviteStepSending:
	default:
		return t, nil
	}
	if t.over || !slices.ContainsFunc(run.Emails, notCalled) {
		return t, nil
	}
	ctx, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	g, live, err := l.refreshRows(ctx, w, run.UID)
	if err != nil {
		return t, err
	}
	t.gone = !live && run.Body != nil
	if live && run.New {
		own, others, err := l.stubRows(w, g, run)
		if err != nil {
			return t, err
		}
		t.changed = others || len(own) == 0
	}
	return t, nil
}

// notCalled reports whether e's send was never called.
func notCalled(e store.InviteEmail) bool {
	return e.Outcome == "" || e.Outcome == store.InviteOutcomeDrafted
}

// updateInvites runs fn on the journal, even when ctx is cancelled, within
// answersLogTimeout, and only during Serve, as updateAnswers.
func (l *Local) updateInvites(ctx context.Context, fn func(*store.InviteLog) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	return l.onWriter(func(*cache.Cache, *served) error {
		err := l.invites.Update(ctx, func(log *store.InviteLog) error {
			if err := fn(log); err != nil || l.inviteFault == nil {
				return err
			}
			return l.inviteFault(*log)
		})
		if err != nil {
			return storeError(err, l.keyFile())
		}
		return nil
	})
}

// errRunGone: the run a step belongs to was removed meanwhile.
var errRunGone = errors.New("the save is no longer in progress")

// advanceRun applies fn to run, here and in the journal; fn may change the rest
// of the log too. On an error the journal is left as it was, and run is changed
// all the same: it is what happened. What became of its guests is counted by
// the write of the journal that succeeds, this one or a later (countOutcomes).
func (l *Local) advanceRun(ctx context.Context, run *store.InviteRun, fn func(*store.InviteRun, *store.InviteLog)) error {
	var next store.InviteRun
	err := l.updateInvites(ctx, func(log *store.InviteLog) error {
		i := slices.IndexFunc(log.Runs, func(x store.InviteRun) bool { return x.ID == run.ID })
		if i < 0 {
			return errRunGone
		}
		next = *run
		next.Emails = slices.Clone(run.Emails)
		fn(&next, log)
		l.countOutcomes(&next, log)
		log.Runs[i] = next
		return nil
	})
	if err != nil {
		fn(run, &store.InviteLog{})
		return err
	}
	*run = next
	return nil
}

// removeRun ends run, in one write with what became of its guests: a run whose
// NotTold cannot be recorded stays.
func (l *Local) removeRun(ctx context.Context, run *store.InviteRun) error {
	return l.updateInvites(ctx, func(log *store.InviteLog) error {
		last := *run
		last.Emails = slices.Clone(run.Emails)
		l.countOutcomes(&last, log)
		log.Runs = slices.DeleteFunc(log.Runs, func(x store.InviteRun) bool { return x.ID == run.ID })
		return nil
	})
}

// postponeRun keeps run at step, to be taken up after the backoff.
func (l *Local) postponeRun(ctx context.Context, run *store.InviteRun, step store.InviteStep) {
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Step, r.NextTry = step, l.o.Now().Add(answerBackoff(r.Attempts))
		r.Attempts++
	})
	if err != nil {
		l.serveLog().Warn("the next try of a meeting's save could not be recorded", "calendar", run.CalendarID, "step", step)
	}
}

// inviteEntry is an activity entry of the meeting called title about guests.
func (l *Local) inviteEntry(title string, kind store.ActivityKind, guests []string, detail string) store.ActivityEntry {
	e := store.ActivityEntry{At: l.o.Now(), Kind: kind, Title: cut(title, maxKept), Detail: detail}
	for _, g := range guests {
		e.Guests = append(e.Guests, cut(g, maxKept))
	}
	return e
}

// noteInvites adds entries to the activity.
func (l *Local) noteInvites(ctx context.Context, calID string, entries ...store.ActivityEntry) {
	if len(entries) == 0 {
		return
	}
	err := l.updateAnswers(ctx, func(log *store.AnswerLog) error { log.Activity = append(log.Activity, entries...); return nil })
	if err != nil {
		l.serveLog().Warn("what became of a meeting's emails could not be added to the activity", "calendar", calID)
	}
}

// inviteCause is answerCause for an email to guests.
func inviteCause(err error) string {
	return strings.ReplaceAll(answerCause(err), "the reply's", "the email's")
}

// createMeeting writes the new meeting of run without its guests (before,
// InviteWrite.Before) and moves run to InviteStepCreated: the emails name its
// row. Without before the run was interrupted here: its row, if there is one,
// goes, as the client was never answered and saves again. The error is the
// client's answer, the run ended or, when pcb cannot tell whether the row
// exists, kept.
func (l *Local) createMeeting(ctx context.Context, w *write, run *store.InviteRun, before []events.Op) error {
	if len(before) == 0 {
		return l.nothingSent(ctx, w, run, mail.Result{Cause: errInterrupted})
	}
	err := l.sendOps(ctx, w, run.UID, cache.Group{UID: run.UID}, before, false)
	if err != nil {
		if mayHaveApplied(err) {
			kept, undo := l.undoCreate(ctx, w, run)
			if undo != nil {
				w.log.Warn("whether a meeting made to invite its guests exists cannot be told yet: it is deleted later", "calendar", w.calID, "cause", inviteCause(undo))
				l.postponeRun(ctx, run, store.InviteStepPrepared)
				return err
			}
			if kept {
				l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationNotSent, run.Emails[0].To, inviteCause(err)+keptDetail))
				err = invitationNotSent(true)
			}
		}
		if err := l.removeRun(ctx, run); err != nil {
			w.log.Warn("a meeting's save that failed could not be dropped from the journal", "calendar", w.calID)
		}
		return err
	}
	var own []store.InviteRow
	g, err := l.read(ctx, w, run.UID, "")
	if err == nil {
		own, _, err = l.stubRows(w, g.group, run)
	}
	if err == nil && len(own) == 0 { // the cache could not store the row
		var fresh cache.Group
		back, cancel := context.WithTimeout(ctx, readBackTimeout)
		fresh, _, err = l.refreshRows(back, w, run.UID)
		cancel()
		if err == nil {
			own, _, err = l.stubRows(w, fresh, run)
		}
	}
	if err == nil && len(own) == 0 {
		err = notConfirmed()
	}
	if err == nil {
		err = l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) { r.Step, r.Created = store.InviteStepCreated, own })
	}
	if err != nil {
		return l.nothingSent(ctx, w, run, mail.Result{Cause: err})
	}
	return nil
}

// sendOps runs ops, a write of the rows before, as execute does.
func (l *Local) sendOps(ctx context.Context, w *write, uid string, before cache.Group, ops []events.Op, whole bool) error {
	p := planned{WritePlan: WritePlan{Ops: ops}}
	if err := l.withKeys(w, func(a *calendar.Access, _ GroupKeys) error { p.memberID = a.MemberID; return nil }); err != nil {
		return err
	}
	return l.execute(ctx, w, uid, before, p, whole)
}

// mayHaveApplied reports whether a write that ended with err (execute) may be
// in Proton all the same: anything but a refusal, or a call that was not
// processed.
func mayHaveApplied(err error) bool {
	var refused *WriteRefusal
	var answered *api.Error
	return !errors.As(err, &refused) && !errors.As(err, &answered) && !errors.Is(err, ErrPreconditionFailed) &&
		!errors.Is(err, ErrHumanVerification) && !errors.Is(err, api.ErrNotSent) && !errors.Is(err, api.ErrSessionEnded)
}

// stubRows are the rows of g that run made and nobody changed since: those of
// Created still under their ETag or, when the create's answer was lost, those
// not there before that hold the parts it signed (Stub, ruling M4-R37). others:
// g has rows that are neither these nor Known, one of them edited or an
// occurrence of the series: somebody's work, and the meeting with it is no
// longer the run's to delete.
func (l *Local) stubRows(w *write, g cache.Group, run *store.InviteRun) (own []store.InviteRow, others bool, err error) {
	if !run.New {
		return nil, false, nil
	}
	made := func(r cache.StoredRow, _ GroupKeys) bool {
		return slices.Contains(run.Created, store.InviteRow{ID: r.ID, ETag: r.ETag})
	}
	if len(run.Created) == 0 {
		sent, err := stubOf(run.Stub)
		if err != nil {
			return nil, false, err
		}
		packets := cache.Pin{Shared: sent.SharedKeyPacket, Calendar: sent.CalendarKeyPacket}
		made = func(r cache.StoredRow, k GroupKeys) bool {
			return partsHold(events.Row{ID: r.ID, UID: r.UID, Raw: r.Raw}, sent, packets, k)
		}
	}
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		for _, r := range g.Rows {
			switch {
			case slices.Contains(run.Known, r.ID):
			case made(r, k):
				own = append(own, store.InviteRow{ID: r.ID, ETag: r.ETag})
			default:
				others = true
			}
		}
		return nil
	})
	return own, others, err
}

// stubOf reads back InviteRun.Stub: what partsHold compares of it.
func stubOf(raw []byte) (events.Body, error) {
	var out events.Body
	if err := json.Unmarshal(raw, &out.WireEvent); err != nil {
		return events.Body{}, errors.New("what a meeting was made of cannot be read back")
	}
	return out, nil
}

// undoCreate deletes the rows run made, as Proton has them now: no error when
// none is left. kept: somebody changed the meeting since, and all of it stays.
func (l *Local) undoCreate(ctx context.Context, w *write, run *store.InviteRun) (kept bool, err error) {
	if !run.New {
		return false, nil
	}
	back, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	g, _, err := l.refreshRows(back, w, run.UID)
	if err != nil {
		return false, err
	}
	own, others, err := l.stubRows(w, g, run)
	if err != nil || others || len(own) == 0 {
		return others, err
	}
	var ops []events.Op
	for _, r := range own {
		ops = append(ops, events.Op{Delete: &events.Delete{ID: r.ID}})
	}
	return false, l.sendOps(ctx, w, run.UID, g, ops, len(own) == len(g.Rows))
}

// nothingSent ends run, of which no email left and none will: why is what
// became of the first. RefuseInvitationNotSent, once the journal says so: until
// then it may say that the emails are to be sent, so nothing is undone, and
// their outcome is unknown to the client.
//
// The row made for run is deleted, unless somebody changed it: the meeting then
// stays, without its guests. When it cannot be deleted, the run stays in the
// journal for that alone.
func (l *Local) nothingSent(ctx context.Context, w *write, run *store.InviteRun, why mail.Result) error {
	detail := inviteCause(why.Cause)
	if why.DraftLeft {
		detail += "; its draft is still in Proton Mail"
	}
	w.log.Warn("the email to a meeting's guests was not sent: nothing was changed", "calendar", w.calID, "step", run.Step,
		"cause", detail, "error", unclassified(why.Cause), "draft_left", why.DraftLeft, "delete_cause", deleteCause(why.DeleteErr))
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Step, r.Emails[0].Outcome = store.InviteStepSending, store.InviteOutcomeNotSent
	})
	if err != nil {
		w.log.Warn("that the guests of a meeting were not emailed could not be recorded: its save goes on later", "calendar", w.calID)
		l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationOutcomeUnknown, run.Emails[0].To,
			"it was not sent, and pcb could not record it: it may be sent later"))
		return invitationUnknown()
	}
	return l.undoRun(ctx, w, run, detail)
}

// undoRun ends run, whose first email is recorded as not sent, as nothingSent
// says. detail is why, for the activity; "" when it has said it already.
func (l *Local) undoRun(ctx context.Context, w *write, run *store.InviteRun, detail string) error {
	kept, err := l.undoCreate(ctx, w, run)
	switch {
	case err != nil:
		w.log.Warn("a meeting made to invite its guests could not be deleted yet", "calendar", w.calID, "cause", inviteCause(err))
		l.postponeRun(ctx, run, store.InviteStepSending)
	default:
		if err := l.removeRun(ctx, run); err != nil {
			w.log.Warn("a meeting's save that was not sent could not be dropped from the journal", "calendar", w.calID)
		}
	}
	if kept {
		detail = strings.TrimPrefix(detail+keptDetail, "; ")
	}
	if detail != "" {
		l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationNotSent, run.Emails[0].To, detail))
	}
	return invitationNotSent(kept)
}

// keptDetail ends the activity's detail of a new meeting undoCreate kept.
const keptDetail = "; the meeting was changed meanwhile, so it was kept without its guests, who were not invited"

// invitationNotSent refuses a save none of whose emails left. kept: the meeting
// it made stays (undoCreate).
func invitationNotSent(kept bool) error {
	reason := "the email to the guests could not be sent, so the change was not saved"
	if kept {
		reason = "the email to the guests could not be sent, and the meeting was changed meanwhile: it was kept without its guests"
	}
	return answerFailed(&WriteRefusal{Code: RefuseInvitationNotSent, Status: http.StatusBadGateway, Reason: reason},
		"save the change again; pcb's log says why it was not sent")
}

// invitationUnknown refuses a save whose first email may have left.
func invitationUnknown() error {
	return answerFailed(&WriteRefusal{Code: RefuseInvitationOutcomeUnknown, Status: http.StatusGatewayTimeout,
		Reason: "pcb cannot tell yet whether the email to the guests was sent; it keeps checking"},
		"do not save the change again yet: Proton Mail's Sent folder shows whether the email left")
}

// composeEmails makes run's emails, now that its event has a row for them to
// name, and moves it to InviteStepSending.
func (l *Local) composeEmails(ctx context.Context, w *write, run *store.InviteRun) error {
	st, err := l.read(ctx, w, run.UID, "")
	if err != nil {
		return fmt.Errorf("%w: %w", errNotTried, err)
	}
	made := slices.Clone(run.Emails)
	for i := range made {
		e := &made[i]
		evs, err := eventsOf(e.Events)
		if err != nil {
			return err
		}
		in := mail.Invite{Kind: mailKind(e.Kind), From: run.From, Now: l.o.Now()}
		for _, f := range e.Changed {
			in.Changed = append(in.Changed, mail.Field(f))
		}
		for _, ev := range evs {
			id, err := sharedEventID(st.group, e.RecurrenceID)
			if err != nil {
				return err
			}
			in.Events = append(in.Events, mail.InviteEvent{Event: ev, SharedEventID: id})
			if organizer, ok := ev.Get("ORGANIZER"); ok {
				if name, _ := organizer.Param("CN"); !strings.EqualFold(name, run.From) {
					in.FromName = name
				}
			}
		}
		m, err := mail.BuildInvite(in)
		if err != nil {
			return err
		}
		e.Subject, e.Body, e.ICS, e.Events, e.Changed = m.Subject, m.Body, m.ICS, nil, nil
	}
	return l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) { r.Step, r.Emails = store.InviteStepSending, made })
}

func mailKind(k store.InviteEmailKind) mail.InviteKind {
	for kind, name := range emailKinds {
		if name == k {
			return kind
		}
	}
	return 0
}

// sharedEventID is Proton's ID, the same for every guest, of the row of g an
// email is about: the exception row at rid, or the master (nil).
func sharedEventID(g cache.Group, rid *int64) (string, error) {
	var found *cache.StoredRow
	for i := range g.Rows {
		r := &g.Rows[i]
		same := rid == nil && r.RecurrenceID == nil || rid != nil && r.RecurrenceID != nil && *rid == *r.RecurrenceID
		if same && (found == nil || r.LastEdit >= found.LastEdit) { // the one the render serves
			found = r
		}
	}
	var f struct{ SharedEventID string }
	if found == nil || json.Unmarshal(found.Raw, &f) != nil || f.SharedEventID == "" {
		return "", errors.New("the event the email is about has no row")
	}
	return f.SharedEventID, nil
}

// sendEmails sends what is left of run's emails, in order, and moves it to
// InviteStepTold. An email whose send was called is read back, never sent
// again. While none has left, one that did not ends the run (nothingSent), and
// one that may have left stops it; after that a failure only leaves its guests
// untold. t is what a run left in the journal found: an email that must not
// leave any more is given up, and one that could not be tried stops the run
// where it is, to go on at its next try.
func (l *Local) sendEmails(ctx context.Context, w *write, run *store.InviteRun, book *guestBook, t takenUp) error {
	send, cancel := context.WithTimeout(ctx, cmp.Or(l.answerSend, inviteSend))
	defer cancel()
	left := false
	var entries []store.ActivityEntry
	for i := range run.Emails {
		var res mail.Result
		tried, again := !settled(run.Emails[i]), unsettled(run.Emails[i])
		if tried {
			var later error
			if res, later = l.settleEmail(send, w.account, run, i, book, t.on && !t.over, t.stop(left)); later != nil {
				w.log.Warn("the emails to a meeting's guests cannot be sent yet", "calendar", w.calID, "cause", inviteCause(later), "error", unclassified(later))
				l.postponeRun(ctx, run, store.InviteStepSending)
				l.noteInvites(ctx, w.calID, entries...)
				return later
			}
			if t.on && lastDraft(run, res) {
				t.drafts = res.Cause // nor for the emails left
			}
			if res.Outcome == mail.OutcomeUnknown {
				w.log.Warn("an email to a meeting's guests may have been sent", "calendar", w.calID, "cause", inviteCause(res.Cause), "error", unclassified(res.Cause))
			}
		}
		e := &run.Emails[i]
		switch {
		case e.Outcome == store.InviteOutcomeSent:
			left = true
		case left:
		case e.Outcome == store.InviteOutcomeNotSent && !tried:
			return l.undoRun(ctx, w, run, "")
		case e.Outcome == store.InviteOutcomeNotSent:
			return l.nothingSent(ctx, w, run, res)
		default:
			l.postponeRun(ctx, run, store.InviteStepSending)
			if !again { // said once, whatever the number of tries
				l.noteInvites(ctx, w.calID, l.emailEntry(run, e, res))
			}
			return invitationUnknown()
		}
		if tried {
			entries = append(entries, l.emailEntry(run, e, res))
		}
	}
	if len(run.Skipped) > 0 {
		entries = append(entries, l.inviteEntry(run.Title, store.ActivityGuestsNotTold, run.Skipped, skippedDetail))
	}
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Step, r.Attempts, r.NextTry = store.InviteStepTold, 0, l.o.Now().Add(answerBackoff(0))
	})
	if err != nil {
		w.log.Warn("a meeting's save could not record that its emails were sent", "calendar", w.calID)
	}
	l.noteInvites(ctx, w.calID, entries...)
	return nil
}

// skippedDetail is why the activity names a run's Skipped.
const skippedDetail = "Proton cannot send to them"

// emailEntry is the activity entry of e, just settled as res says.
func (l *Local) emailEntry(run *store.InviteRun, e *store.InviteEmail, res mail.Result) store.ActivityEntry {
	switch {
	case e.Outcome == store.InviteOutcomeSent:
		kind := map[store.InviteEmailKind]store.ActivityKind{store.InviteEmailCancel: store.ActivityCancellationSent,
			store.InviteEmailUpdate: store.ActivityUpdateSent, store.InviteEmailInvitation: store.ActivityInvitationSent}[e.Kind]
		return l.inviteEntry(run.Title, kind, e.To, "")
	case e.Outcome != store.InviteOutcomeNotSent:
		return l.inviteEntry(run.Title, store.ActivityInvitationOutcomeUnknown, e.To, inviteCause(res.Cause))
	}
	detail := inviteCause(res.Cause)
	if e.Kind == store.InviteEmailInvitation {
		detail = "not invited, so not added to the meeting: " + detail
	}
	if res.DraftLeft {
		detail += "; the email's draft is still in Proton Mail"
	}
	return l.inviteEntry(run.Title, store.ActivityGuestsNotTold, e.To, detail)
}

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

// anyLeft reports whether an email of run surely left.
func anyLeft(run *store.InviteRun) bool {
	return slices.ContainsFunc(run.Emails, func(e store.InviteEmail) bool { return e.Outcome == store.InviteOutcomeSent })
}

// dropped are the guests run was adding whose invitation did not leave: they
// are left out of the meeting.
func dropped(run *store.InviteRun) []string {
	var out []string
	for _, e := range run.Emails {
		if e.Kind == store.InviteEmailInvitation && e.Outcome == store.InviteOutcomeNotSent {
			out = append(out, e.To...)
		}
	}
	return out
}

func containsFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(x string) bool { return strings.EqualFold(x, s) })
}

// inviteJournal records the steps of run's email i (mail.Journal).
type inviteJournal struct {
	l   *Local
	run *store.InviteRun
	i   int
}

func (j inviteJournal) Drafted(ctx context.Context, draftID string) error {
	return j.l.advanceRun(ctx, j.run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Emails[j.i].DraftID, r.Emails[j.i].Outcome = draftID, store.InviteOutcomeDrafted
	})
}

// Sending counts the email in the rate too: from then on it may have left.
func (j inviteJournal) Sending(ctx context.Context) error {
	return j.l.advanceRun(ctx, j.run, func(r *store.InviteRun, log *store.InviteLog) {
		e, now := &r.Emails[j.i], j.l.o.Now()
		e.Outcome, e.SendAt = store.InviteOutcomeSending, now
		log.Sent = append(log.Sent, store.SentCount{At: now, Recipients: len(e.To)})
	})
}

// settleEmail sends run's email i, or reads it back when its send was called
// already, and records what became of it. stop, when set, is why one never
// called is given up instead. resumed: when it could not be tried, or failed
// before its send was called for a cause that passes, nothing is decided and
// later is why.
func (l *Local) settleEmail(ctx context.Context, account string, run *store.InviteRun, i int, book *guestBook, resumed bool, stop error) (res mail.Result, later error) {
	e := run.Emails[i]
	switch {
	case unsettled(e):
		res = l.resolveDraft(context.WithoutCancel(ctx), account, e.DraftID, e.SendAt)
	case stop != nil:
		res = l.giveUpDraft(ctx, account, e.DraftID, stop)
	default:
		res = l.sendInvitation(ctx, account, run, i, book, resumed)
		if resumed && l.passes(ctx, run, i, res) {
			if res.DraftID != "" && !res.DraftLeft { // deleted: the next try makes another
				run.Emails[i].DraftID, run.Emails[i].Outcome = "", ""
			}
			if draftUnanswered(res) {
				run.Unanswered++ // recorded with the next try (postponeRun)
			}
			return res, res.Cause
		}
	}
	outcome := store.InviteOutcomeUnknown
	switch res.Outcome {
	case mail.OutcomeSent:
		outcome = store.InviteOutcomeSent
	case mail.OutcomeNotSent:
		outcome = store.InviteOutcomeNotSent
	case mail.OutcomeUnknown:
	}
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		e := &r.Emails[i]
		e.Outcome = outcome
		if r.Step == store.InviteStepWritten && e.Kind == store.InviteEmailInvitation && outcome == store.InviteOutcomeNotSent {
			r.Step, r.Attempts = store.InviteStepTold, 0 // written with its guests, whom another write takes off
		}
	})
	if err != nil {
		l.serveLog().Warn("the outcome of an email to a meeting's guests could not be recorded", "calendar", run.CalendarID)
	}
	return res, nil
}

// passes reports whether res, of run's email i, says only that it could not be
// sent now: its send was not called, for want of a session, of keys, of a human
// verification or of an answer of Proton's. Not so the last draft it may ask
// for (lastDraft).
func (l *Local) passes(ctx context.Context, run *store.InviteRun, i int, res mail.Result) bool {
	if res.Outcome != mail.OutcomeNotSent || !notCalled(run.Emails[i]) || lastDraft(run, res) {
		return false
	}
	return errors.Is(res.Cause, errNotTried) || errors.Is(res.Cause, mail.ErrDraftUnread) || humanVerificationAsked(res.Cause) || api.SessionWide(ctx, res.Cause)
}

// draftUnanswered reports whether res is of a draft Proton may have made
// without saying so.
func draftUnanswered(res mail.Result) bool {
	return res.Outcome == mail.OutcomeNotSent && res.DraftID == "" && errors.Is(res.Cause, mail.ErrAmbiguous)
}

// lastDraft reports whether res is of an unanswered draft, and the last one run
// may ask for (draftTries).
func lastDraft(run *store.InviteRun, res mail.Result) bool {
	return draftUnanswered(res) && run.Unanswered >= draftTries-1
}

// sendInvitation sends run's email i, whose send was never called, to its
// guests, each as book says; those book lacks are looked up. When ctx's time
// ran out during the send, it is read back here (as sendReply). resumed: a
// draft it could not try to send is left for the next try.
func (l *Local) sendInvitation(ctx context.Context, account string, run *store.InviteRun, i int, book *guestBook, resumed bool) mail.Result {
	e := &run.Emails[i]
	notTried := func(cause error) mail.Result {
		cause = errors.Join(errNotTried, cause)
		if resumed {
			return mail.Result{Outcome: mail.OutcomeNotSent, DraftID: e.DraftID, Cause: cause, DraftLeft: e.DraftID != ""}
		}
		return l.giveUpDraft(ctx, account, e.DraftID, cause)
	}
	_, ks := l.r.acquire()
	defer l.r.release(ks)
	if ks == nil || ks.account != account {
		return notTried(errKeysDropped())
	}
	from, kr, ok := ks.sender(run.From)
	if !ok {
		return l.giveUpDraft(ctx, account, e.DraftID, errors.New("the address to send from has no unlocked key"))
	}
	if err := l.completeBook(ctx, account, e.To, book); err != nil {
		return notTried(err)
	}
	var to []mail.Addressee
	for _, email := range e.To {
		rcp, ok := book.recipients[strings.ToLower(email)]
		if !ok {
			return l.giveUpDraft(ctx, account, e.DraftID, mail.ErrUnreachable)
		}
		to = append(to, mail.Addressee{Email: email, Recipient: rcp})
	}
	msg := mail.Message{Subject: e.Subject, Body: e.Body, Method: "REQUEST", ICS: e.ICS}
	if e.Kind == store.InviteEmailCancel {
		msg.Method = "CANCEL"
	}
	res := l.mailCall(ctx, account, mail.Result{Outcome: mail.OutcomeNotSent}, func(ctx context.Context, c *api.Client) mail.Result {
		return mail.Send(ctx, c, from, kr, to, msg, e.DraftID, inviteJournal{l, run, i}, l.o.Now)
	})
	if res.Outcome == mail.OutcomeUnknown && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return l.resolveDraft(context.WithoutCancel(ctx), account, e.DraftID, e.SendAt)
	}
	return res
}

// completeBook looks up those of emails that book says nothing of: a run taken
// up from the journal has an empty one.
func (l *Local) completeBook(ctx context.Context, account string, emails []string, book *guestBook) error {
	var missing []string
	for _, email := range emails {
		email = strings.ToLower(email)
		if _, ok := book.recipients[email]; !ok && !book.unreachable[email] && !slices.Contains(missing, email) {
			missing = append(missing, email)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	found, unreachable, err := l.recipients(ctx, account, missing)
	if err != nil {
		return err
	}
	maps.Copy(found, book.recipients)
	maps.Copy(unreachable, book.unreachable)
	book.recipients, book.unreachable = found, unreachable
	return nil
}

// resolveLate reads back the emails of run, written already, whose outcome was
// not known. A guest whose invitation did not leave is taken off the meeting by
// another write: run then goes back to InviteStepTold (settleEmail). Else it
// ends, or waits for the next try.
func (l *Local) resolveLate(ctx context.Context, w *write, run *store.InviteRun) {
	var entries []store.ActivityEntry
	for i := range run.Emails {
		if !unsettled(run.Emails[i]) {
			continue
		}
		res, _ := l.settleEmail(ctx, w.account, run, i, &guestBook{}, true, nil)
		if e := &run.Emails[i]; !unsettled(*e) {
			entries = append(entries, l.emailEntry(run, e, res))
		}
	}
	l.noteInvites(ctx, w.calID, entries...)
	if run.Step == store.InviteStepWritten {
		l.endWritten(ctx, w, run)
	}
}

// settled reports whether what became of e is known.
func settled(e store.InviteEmail) bool {
	return e.Outcome == store.InviteOutcomeSent || e.Outcome == store.InviteOutcomeNotSent
}

// unsettled reports whether e may have left.
func unsettled(e store.InviteEmail) bool {
	return e.Outcome == store.InviteOutcomeSending || e.Outcome == store.InviteOutcomeUnknown
}

// recordInvited makes the write of run, whose emails are over, and ends it. A
// write that fails, or an email whose outcome is not known, keeps it.
func (l *Local) recordInvited(ctx context.Context, w *write, run *store.InviteRun, book guestBook) {
	err := l.writeInvited(ctx, w, run, book)
	if err != nil {
		w.log.Warn("the guests of a meeting were told, and the change is not in Proton", "calendar", w.calID,
			"cause", inviteCause(err), "error", unclassified(err), "over", errors.Is(err, errMeetingGone))
		detail := inviteCause(err)
		if errors.Is(err, errMeetingGone) {
			detail = errMeetingGone.Error()
		}
		if run.Attempts == 0 || errors.Is(err, errMeetingGone) { // said once, whatever the number of tries
			l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationNotRecorded, nil, detail))
		}
	}
	switch {
	case err == nil:
		l.endWritten(ctx, w, run)
	case errors.Is(err, errMeetingGone):
		l.endRun(ctx, w, run)
	default:
		l.postponeRun(ctx, run, store.InviteStepTold)
	}
}

// endWritten ends run, which Proton holds, unless an email of it is unsettled.
func (l *Local) endWritten(ctx context.Context, w *write, run *store.InviteRun) {
	if slices.ContainsFunc(run.Emails, unsettled) {
		l.postponeRun(ctx, run, store.InviteStepWritten)
		return
	}
	l.endRun(ctx, w, run)
}

func (l *Local) endRun(ctx context.Context, w *write, run *store.InviteRun) {
	if err := l.removeRun(ctx, run); err != nil {
		w.log.Warn("a meeting's save that is over could not be dropped from the journal", "calendar", w.calID)
	}
	l.forgetNotTold(ctx, w, run.UID)
}

// writeInvited writes run's Body, or deletes its meeting, over the rows as
// Proton holds them now: nobody is told anything, the guests dropped
// are left out, and an answer given since they were told stays. nil when Proton
// holds it, already or from now on; errMeetingGone when there is nothing to
// write it to. book is runInvite's. The calendar's lock is held (w).
func (l *Local) writeInvited(ctx context.Context, w *write, run *store.InviteRun, book guestBook) error {
	ctx = WithAccountURL(ctx)
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	g, p, err := l.planInvited(pre, w, run, &book)
	if err == nil && len(p.Ops) > 0 {
		err = l.sendable(pre)
	}
	if err != nil {
		return l.unsent(ctx, pre, w.calID, err)
	}
	if len(p.Ops) == 0 {
		return nil
	}
	return l.execute(ctx, w, run.UID, g, p, run.Body == nil)
}

// planInvited is writeInvited's plan, on the rows g read from Proton.
func (l *Local) planInvited(ctx context.Context, w *write, run *store.InviteRun, book *guestBook) (g cache.Group, p planned, err error) {
	fresh, err := l.listRows(ctx, w, run.UID)
	if err != nil {
		return g, p, err
	}
	if run.Body != nil { // a delete encrypts nothing (ruling M4-R27)
		pins, err := l.pinned(ctx, w, rowIDs(fresh))
		if err != nil {
			return g, p, err
		}
		if id, field := changedPackets(pins, fresh); id != "" {
			w.log.Warn("refusing a write: a row's key packet changed since pcb first stored it", "calendar", w.calID, "row", id, "field", field)
			return g, p, refusal(refused(RefuseUntrustedKey, "a key packet of the event changed since pcb read it"))
		}
	}
	if err := l.storeRows(ctx, w, run.UID, fresh); err != nil {
		return g, p, err
	}
	st, err := l.read(ctx, w, run.UID, "")
	switch {
	case err != nil:
		return g, p, err
	case !st.live && run.Body == nil:
		return st.group, p, nil
	case !st.live:
		return g, p, errMeetingGone
	case run.Body == nil:
		p, err = l.plan(w, st.group, func(g Group, _ *calendar.Access) (WritePlan, error) { return PlanDelete(g) })
		return st.group, p, err
	}
	body, err := ical.ParseJournalled(run.Body)
	if err != nil {
		return g, p, planFault()
	}
	out := dropped(run)
	body = withoutGuests(body, out)
	for _, e := range run.Emails { // the guests who may be given the event's key
		if e.Kind != store.InviteEmailInvitation {
			continue
		}
		to := slices.DeleteFunc(slices.Clone(e.To), func(email string) bool { return containsFold(out, email) })
		if err := l.completeBook(ctx, w.account, to, book); err != nil {
			return g, p, err
		}
	}
	p, err = l.planWith(ctx, w, run.UID, st.group, true, true, book.canon(), func(g Group, d Defaults) (WritePlan, error) {
		d.Statuses = run.Statuses
		d.GuestKey = func(email string) *crypto.KeyRing {
			if rcp := book.recipients[strings.ToLower(email)]; rcp.Internal {
				return rcp.Key
			}
			return nil
		}
		return PlanTold(g, body, d)
	})
	return st.group, p, err
}

// withoutGuests is in without the ATTENDEE lines of emails.
func withoutGuests(in ical.Incoming, emails []string) ical.Incoming {
	if len(emails) == 0 {
		return in
	}
	strip := func(we ical.WriteEvent) ical.WriteEvent {
		we.Comp = we.Comp.Clone()
		we.Comp.Items = slices.DeleteFunc(we.Comp.Items, func(it ical.Item) bool {
			return it.Comp == nil && strings.EqualFold(it.Prop.Name, "ATTENDEE") && containsFold(emails, calAddress(it.Prop.Value))
		})
		return we
	}
	if in.Master != nil {
		in.Master = new(strip(*in.Master))
	}
	all := make(map[int64]ical.WriteEvent, len(in.Exceptions))
	for rid, we := range in.Exceptions {
		all[rid] = strip(we)
	}
	in.Exceptions = all
	return in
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
