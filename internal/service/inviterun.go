package service

// The sending run of a meeting's save (design 2026-12-20-invites §8): the
// emails to its guests, then the write. Each step is in the journal
// (invites.sealed) before it is made, so that a run left at any of them can be
// taken up from the journal alone (inviteloop.go).
//
// The rule it serves: an email is sent at most once, and once one has surely
// left Proton is written, unless somebody changed the meeting there since
// (invitechanged.go); before that nothing is, and a row made for the occasion is
// deleted again.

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
	// errInterrupted: pcb stopped before any email of the save left. It is never
	// sent later: the calendar app was not told that the save succeeded.
	errInterrupted = errors.New("pcb stopped before the guests were emailed")
	// errMeetingOver: nobody is told of a meeting that is over (design §7.2).
	errMeetingOver = errors.New("the meeting is over")
)

// newInviteRun is the record of t's run, nothing called yet.
func (l *Local) newInviteRun(t telling) (*store.InviteRun, error) {
	p := t.plan.Invite
	now := l.o.Now()
	run := &store.InviteRun{
		ID: rand.Text(), CalendarID: t.w.calID, UID: t.uid, Name: t.name,
		New: t.plan.Created, Statuses: p.Statuses, Deleted: p.Deleted, Skipped: t.skipped, Filled: p.Filled, Planned: p.Planned, Own: p.Own, Known: storedIDs(t.state.group),
		Started: now, NextTry: now.Add(answerBackoff(0)), Ends: p.Ends,
	}
	for _, last := range t.plan.LastTold {
		last.Run = run.ID
		run.LastTold = append(run.LastTold, last)
	}
	for _, op := range p.Before {
		if op.Create == nil {
			continue // the series' SEQUENCE, which no undo takes back
		}
		stub, err := json.Marshal(*op.Create)
		if err != nil {
			return nil, planFault()
		}
		run.Stubs = append(run.Stubs, stub)
	}
	if run.New && len(run.Stubs) == 0 {
		return nil, planFault()
	}
	if p.Cancelled != nil {
		run.Cancelled = calendarOf([]ical.Component{*p.Cancelled})
	}
	if !p.Delete {
		run.Body = p.Body.Bytes()
		if _, err := ical.ParseJournalled(run.Body); err != nil { // else it could never be written
			return nil, planFault()
		}
	}
	run.Tokens = map[string]string{}
	for _, g := range p.Groups {
		for _, ev := range g.Events {
			maps.Copy(run.Tokens, guestTokens(ev))
			if seq, _ := sequence(ev); p.Delete {
				run.Sequence = max(run.Sequence, seq)
			}
		}
		e := store.InviteEmail{Kind: emailKinds[g.Kind], To: g.To, RecurrenceID: g.RecurrenceID, NoRow: g.NoRow, Ends: g.Ends, Events: calendarOf(g.Events)}
		for _, f := range g.Changed {
			e.Changed = append(e.Changed, string(f))
		}
		run.Emails = append(run.Emails, e)
		organizer, _ := g.Events[0].Get("ORGANIZER")
		run.From = calAddress(organizer.Value)
		if g.RecurrenceID == nil || run.Title == "" { // the series' rather than an occurrence's
			run.Title = titleOf(g.Events[0])
		}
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
// A save's is detached from its caller: a client that hangs up stops nothing. One
// taken up stops at its next step once ctx ends (pcb shuts down), its try not
// counted. The error is the client's answer (design §8):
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
// A run left in the journal no email of which may have left ends there as not
// sent. Another has one more error: what kept Proton from being asked (takeUp,
// notCalled). Nothing was decided then, and the run stays at its step with its
// next try, until it is given up (postponeRun).
func (l *Local) runInvite(ctx context.Context, w *write, run *store.InviteRun, p InviteWrite, book guestBook) error {
	if run.Step == "" {
		ctx = context.WithoutCancel(ctx)
	}
	if ctx.Value(inviteTryKey{}) == nil {
		ctx = withTry(ctx, &inviteTry{}) // a save's
	}
	ctx = l.withRecordBudget(WithAccountURL(ctx))
	if run.Step == store.InviteStepPrepared || run.Step == store.InviteStepCreated {
		return l.nothingSent(ctx, w, run, mail.Result{Cause: errInterrupted})
	}
	again, err := l.takeUp(ctx, w, run)
	if err != nil {
		l.postponeRun(ctx, run, run.Step, err)
		return err
	}
	if run.Step == "" {
		run.Step = store.InviteStepPrepared
		err := l.updateInvites(ctx, func(log *store.InviteLog) error { log.Runs = append(log.Runs, *run); return nil })
		if err != nil {
			return err
		}
	}
	if run.Step == store.InviteStepPrepared && len(run.Stubs) > 0 {
		if err := l.createRows(ctx, w, run, p.Before); err != nil {
			return err
		}
	}
	if run.Step == store.InviteStepPrepared || run.Step == store.InviteStepCreated {
		if err := l.composeEmails(ctx, w, run); err != nil {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	if run.Step == store.InviteStepTold {
		l.recordInvited(ctx, w, run, book)
	}
	return nil
}

// takenUp is what a run left in the journal finds; the zero value is a save's.
type takenUp struct {
	on     bool
	gone   bool // its meeting
	over   bool
	drafts error // why no draft is asked for any more (draftTries, giveUpTries)
}

// about is t for e: the one occurrence it is about may be over before the
// meeting is.
func (t takenUp) about(e store.InviteEmail, now time.Time) takenUp {
	t.over = t.over || t.on && !e.Ends.IsZero() && !now.Before(e.Ends)
	return t
}

// stop is why an email whose send was never called is given up: its meeting is
// over, or gone (whose delete is told all the same), or none left before it
// (left), or Proton makes no drafts. nil: it is sent.
func (t takenUp) stop(left bool) error {
	switch {
	case !t.on:
		return nil
	case t.over:
		return errMeetingOver
	case !left:
		return errInterrupted
	case t.gone:
		return errMeetingGone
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
	if run.Step != store.InviteStepSending || run.Body == nil || t.over || !mayBeOut(run) || !slices.ContainsFunc(run.Emails, notCalled) {
		return t, nil // no email of it is to be sent, or whatever became of its meeting
	}
	ctx, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	_, live, err := l.refreshRows(ctx, w, run.UID)
	t.gone = !live
	return t, err
}

// mayBeOut reports whether an email of run left, or may have.
func mayBeOut(run *store.InviteRun) bool {
	return anyLeft(run) || slices.ContainsFunc(run.Emails, unsettled)
}

// notCalled reports whether e's send was never called.
func notCalled(e store.InviteEmail) bool {
	return e.Outcome == "" || e.Outcome == store.InviteOutcomeDrafted
}

// updateInvites runs fn on the journal, even when ctx is cancelled, within
// recordContext, and only during Serve, as updateAnswers.
func (l *Local) updateInvites(ctx context.Context, fn func(*store.InviteLog) error) error {
	ctx, done := recordContext(ctx)
	defer done()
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
// the write of the journal that succeeds, this one or a later (countOutcomes,
// keepCancelled). At another step, a try starts anew (inviteTry.answered).
func (l *Local) advanceRun(ctx context.Context, run *store.InviteRun, fn func(*store.InviteRun, *store.InviteLog)) error {
	defer func(step store.InviteStep) {
		if run.Step != step {
			tryOf(ctx).answered.Store(false)
		}
	}(run.Step)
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
		keepCancelled(&next, log)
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
		keepCancelled(&last, log)
		endRuns(log, func(r store.InviteRun) bool { return r.ID == run.ID })
		return nil
	})
}

// endRuns takes the runs that are over out of log. The numbers their guests may
// know stay (keepCancelled): nothing takes them back any more.
func endRuns(log *store.InviteLog, over func(store.InviteRun) bool) {
	log.Runs = slices.DeleteFunc(log.Runs, func(r store.InviteRun) bool {
		if !over(r) {
			return false
		}
		for i := range log.LastTold {
			if log.LastTold[i].Run == r.ID {
				log.LastTold[i].Run = ""
			}
		}
		return true
	})
	log.LastTold = mergeTold(log.LastTold)
}

// keepCancelled records in log the cancellation of run, a delete, from the
// moment it may have left until its meeting is over (a series without end: for a
// year), and takes it back when it did not leave after all. Of any other run it
// keeps what no row says (InviteRun.LastTold) alike, each until it is over: once
// one email left the save is written, and the rows of its dates are gone even if
// theirs did not.
func keepCancelled(run *store.InviteRun, log *store.InviteLog) {
	log.Cancelled = slices.DeleteFunc(log.Cancelled, func(c store.Cancelled) bool { return c.Run == run.ID })
	log.LastTold = slices.DeleteFunc(log.LastTold, func(d store.LastTold) bool { return d.Run == run.ID })
	if !anyLeft(run) && !slices.ContainsFunc(run.Emails, unsettled) {
		return
	}
	if run.Body != nil {
		log.LastTold = append(log.LastTold, run.LastTold...)
		return
	}
	until := run.Ends
	if until.IsZero() {
		until = run.Started.AddDate(1, 0, 0)
	}
	log.Cancelled = append(log.Cancelled, store.Cancelled{Run: run.ID, UID: run.UID, Sequence: run.Sequence, Until: until})
}

// mergeTold is told with one record of the same thing: its highest SEQUENCE, until
// the latest end. Those of a run in progress stay apart, as it may take them back.
func mergeTold(told []store.LastTold) []store.LastTold {
	var out []store.LastTold
	for _, d := range told {
		i := slices.IndexFunc(out, func(o store.LastTold) bool {
			return o.Run == d.Run && o.UID == d.UID && o.GivenUp == d.GivenUp && sameDate(o.RecurrenceID, d.RecurrenceID)
		})
		if i < 0 {
			out = append(out, d)
			continue
		}
		out[i].Sequence = max(out[i].Sequence, d.Sequence)
		if d.Until.After(out[i].Until) {
			out[i].Until = d.Until
		}
	}
	return out
}

// keepTold records told, what guests know by a SEQUENCE that no row will say once
// the write to come is made, although no email of it says so. One that cannot be
// recorded stops no write that tells nobody.
func (l *Local) keepTold(ctx context.Context, w *write, told []store.LastTold) {
	if len(told) == 0 {
		return
	}
	err := l.updateInvites(ctx, func(log *store.InviteLog) error {
		log.LastTold = mergeTold(append(log.LastTold, told...))
		return nil
	})
	if err != nil {
		w.log.Warn("the version of a date its guests were told could not be recorded: they may not get its next change", "calendar", w.calID)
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

// nothingSent ends run, of which no email left and none will: why is what
// became of the first. RefuseInvitationNotSent, once the journal says so: until
// then it may say that the emails are to be sent, so nothing is undone, and
// their outcome is unknown to the client.
//
// The rows made for run are deleted, unless somebody changed them: the meeting,
// or the occurrence, then stays, without its guests. When they cannot be
// deleted, the run stays in the journal for that alone.
func (l *Local) nothingSent(ctx context.Context, w *write, run *store.InviteRun, why mail.Result) error {
	detail := inviteCause(why.Cause)
	if why.DraftLeft {
		detail += "; its draft is still in Proton Mail"
	}
	w.log.Warn("the email to a meeting's guests was not sent: nothing was changed", "calendar", w.calID, "step", run.Step,
		"cause", detail, "error", unclassified(why.Cause), "draft_left", why.DraftLeft, "delete_cause", deleteCause(why.DeleteErr, inviteCause))
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Step, r.Emails[0].Outcome, r.Emails[0].Why = store.InviteStepSending, store.InviteOutcomeNotSent, detail
	})
	if err != nil {
		w.log.Warn("that the guests of a meeting were not emailed could not be recorded: its save ends later", "calendar", w.calID)
		l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationOutcomeUnknown, run.Emails[0].To,
			"it was not sent, and pcb could not record it: pcb checks it again"))
		return invitationUnknown()
	}
	return l.undoRun(ctx, w, run)
}

// undoRun ends run, whose first email is recorded as not sent, as nothingSent
// says. The activity says why once.
func (l *Local) undoRun(ctx context.Context, w *write, run *store.InviteRun) error {
	first, detail := &run.Emails[0], ""
	if first.Said != store.InviteOutcomeNotSent {
		detail = first.Why
	}
	kept, err := l.undoCreate(ctx, w, run)
	if kept {
		detail = strings.TrimPrefix(detail+keptDetail(run), "; ")
	}
	if detail != "" { // before the run goes: nothing would say it after
		l.noteInvites(ctx, w.calID, l.inviteEntry(run.Title, store.ActivityInvitationNotSent, first.To, detail))
		first.Said = store.InviteOutcomeNotSent
	}
	if err != nil {
		w.log.Warn("a meeting made to invite its guests could not be deleted yet", "calendar", w.calID, "cause", inviteCause(err))
		l.postponeRun(ctx, run, store.InviteStepSending, err)
	} else if err := l.removeRun(ctx, run); err != nil {
		w.log.Warn("a meeting's save that was not sent could not be dropped from the journal", "calendar", w.calID)
	}
	return invitationNotSent(run, kept)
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
	made, err := l.writeEmails(run, st.group)
	if err != nil {
		return err
	}
	return l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) { r.Step, r.Emails = store.InviteStepSending, made })
}

// writeEmails is run's emails as they are sent, about the rows g.
func (l *Local) writeEmails(run *store.InviteRun, g cache.Group) ([]store.InviteEmail, error) {
	made := slices.Clone(run.Emails)
	for i := range made {
		e := &made[i]
		evs, err := eventsOf(e.Events)
		if err != nil {
			return nil, err
		}
		in := mail.Invite{Kind: mailKind(e.Kind), From: run.From, Now: l.o.Now()}
		for _, f := range e.Changed {
			in.Changed = append(in.Changed, mail.Field(f))
		}
		for _, ev := range evs {
			id, err := sharedEventID(g, e, ev)
			if err != nil {
				return nil, err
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
			return nil, err
		}
		e.Subject, e.Body, e.ICS, e.Events, e.Changed = m.Subject, m.Body, m.ICS, nil, nil
	}
	return made, nil
}

func mailKind(k store.InviteEmailKind) mail.InviteKind {
	for kind, name := range emailKinds {
		if name == k {
			return kind
		}
	}
	return 0
}

// sendEmails sends what is left of run's emails, in order, and moves it to
// InviteStepTold. An email whose send was called is read back, never sent
// again. While none has left, one that did not ends the run (nothingSent), and
// one that may have left stops it; after that a failure only leaves its guests
// untold. t is what a run left in the journal found: an email that must not
// leave any more is given up, and one that could not be tried stops the run
// where it is, to go on at its next try, or, at the last one, is given up too:
// what the others say is then written.
func (l *Local) sendEmails(ctx context.Context, w *write, run *store.InviteRun, book *guestBook, t takenUp) error {
	send, cancel := context.WithTimeout(ctx, cmp.Or(l.answerSend, inviteSend))
	defer cancel()
	left := false
	for i := range run.Emails {
		var res mail.Result
		tried := !settled(run.Emails[i])
		if tried {
			later := ctx.Err() // pcb stops: the next start goes on
			for later == nil {
				at := t.about(run.Emails[i], l.o.Now())
				if res, later = l.settleEmail(ctx, send, w.account, run, i, book, at.on && !at.over, at.stop(left)); later == nil || t.drafts != nil || !lastTry(ctx, run, later) {
					break
				}
				t.drafts, later = later, nil // this one, and those left
			}
			if later != nil {
				w.log.Warn("the emails to a meeting's guests cannot be sent yet", "calendar", w.calID, "cause", inviteCause(later), "error", unclassified(later))
				l.sayOutcomes(ctx, run)
				l.postponeRun(ctx, run, store.InviteStepSending, later)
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
			return l.undoRun(ctx, w, run)
		case e.Outcome == store.InviteOutcomeNotSent:
			return l.nothingSent(ctx, w, run, res)
		default:
			l.sayOutcomes(ctx, run)
			l.postponeRun(ctx, run, store.InviteStepSending, res.Cause)
			return invitationUnknown()
		}
	}
	var skipped []store.ActivityEntry
	if len(run.Skipped) > 0 {
		skipped = append(skipped, l.inviteEntry(run.Title, store.ActivityGuestsNotTold, run.Skipped, skippedDetail))
	}
	l.sayOutcomes(ctx, run, skipped...)
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Step, r.NextTry = store.InviteStepTold, l.o.Now().Add(answerBackoff(0))
		triesAnew(r)
	})
	if err != nil {
		w.log.Warn("a meeting's save could not record that its emails were sent", "calendar", w.calID)
	}
	return nil
}

// skippedDetail is why the activity names a run's Skipped.
const skippedDetail = "Proton cannot send to them"

// sayOutcomes tells the activity, before others, what became of the emails of run
// that it does not say yet: a run taken up says what one that died did not. The
// journal knows that it is said with its next write.
func (l *Local) sayOutcomes(ctx context.Context, run *store.InviteRun, others ...store.ActivityEntry) {
	var entries []store.ActivityEntry
	for i := range run.Emails {
		if e := &run.Emails[i]; e.Said != e.Outcome && (settled(*e) || e.Outcome == store.InviteOutcomeUnknown) {
			entries = append(entries, l.emailEntry(run, e))
			e.Said = e.Outcome
		}
	}
	l.noteInvites(ctx, run.CalendarID, append(entries, others...)...)
}

// emailEntry is the activity entry of what became of e.
func (l *Local) emailEntry(run *store.InviteRun, e *store.InviteEmail) store.ActivityEntry {
	switch {
	case e.Outcome == store.InviteOutcomeSent:
		kind := map[store.InviteEmailKind]store.ActivityKind{store.InviteEmailCancel: store.ActivityCancellationSent,
			store.InviteEmailUpdate: store.ActivityUpdateSent, store.InviteEmailInvitation: store.ActivityInvitationSent}[e.Kind]
		return l.inviteEntry(run.Title, kind, e.To, "")
	case e.Outcome != store.InviteOutcomeNotSent:
		return l.inviteEntry(run.Title, store.ActivityInvitationOutcomeUnknown, e.To, e.Why)
	}
	detail := e.Why
	if e.Kind == store.InviteEmailInvitation {
		detail = "not invited, so not added to the meeting: " + detail
	}
	return l.inviteEntry(run.Title, store.ActivityGuestsNotTold, e.To, detail)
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

// settleEmail sends run's email i within send, or reads it back when its send was
// called already, and records what became of it. stop, when set, is why one never
// called is given up instead. resumed: when it could not be tried, or failed
// before its send was called for a cause that passes, nothing is decided and
// later is why; and a guest Proton cannot send to is left out (leaveOutLost). So
// too for one that would ask for another draft beside the schedule (errDraftNotDue).
func (l *Local) settleEmail(ctx, send context.Context, account string, run *store.InviteRun, i int, book *guestBook, resumed bool, stop error) (res mail.Result, later error) {
	switch e := run.Emails[i]; {
	case unsettled(e):
		res = l.resolveDraft(ctx, account, e.DraftID, e.SendAt)
	case stop != nil:
		if res, later = l.stopDraft(ctx, account, e.DraftID, stop); later != nil {
			return res, later
		}
	default:
		if resumed {
			sent, err := l.leaveOutLost(send, account, run, i, book)
			if err != nil {
				return mail.Result{}, err
			}
			res = sent
			if e := run.Emails[i]; res.Outcome == 0 && e.Unanswered && e.DraftID == "" && tryOf(ctx).asked {
				return mail.Result{}, errDraftNotDue
			}
		}
		if res.Outcome == 0 {
			res = l.sendInvitation(ctx, send, account, run, i, book, resumed)
		}
		if resumed && l.passes(send, run, i, res) {
			if res.DraftID != "" && !res.DraftLeft { // deleted: the next try makes another
				run.Emails[i].DraftID, run.Emails[i].Outcome = "", ""
			}
			if draftUnanswered(res) {
				run.Unanswered++ // recorded with the next try (postponeRun)
				run.Emails[i].Unanswered, tryOf(ctx).lost = true, true
			}
			return res, res.Cause
		}
	}
	outcome, why := store.InviteOutcomeUnknown, inviteCause(res.Cause)
	switch res.Outcome {
	case mail.OutcomeSent:
		outcome, why = store.InviteOutcomeSent, ""
	case mail.OutcomeNotSent:
		outcome = store.InviteOutcomeNotSent
		if res.DraftLeft {
			why += "; the email's draft is still in Proton Mail"
		}
	case mail.OutcomeUnknown:
	}
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		e := &r.Emails[i]
		e.Outcome, e.Why = outcome, why
		if r.Step == store.InviteStepWritten && e.Kind == store.InviteEmailInvitation && outcome == store.InviteOutcomeNotSent {
			r.Step = store.InviteStepTold // written with its guests, whom another write takes off
			triesAnew(r)
		}
	})
	if err != nil {
		l.serveLog().Warn("the outcome of an email to a meeting's guests could not be recorded", "calendar", run.CalendarID)
	}
	return res, nil
}

// passes reports whether res, of run's email i, says only that it could not be
// sent now: its send was not called, for want of a session, of keys, of a human
// verification, of the permission to send or of an answer of Proton's. Not so the last draft it may ask
// for (lastDraft).
func (l *Local) passes(ctx context.Context, run *store.InviteRun, i int, res mail.Result) bool {
	if res.Outcome != mail.OutcomeNotSent || !notCalled(run.Emails[i]) || lastDraft(run, res) {
		return false
	}
	return draftUnanswered(res) || errors.Is(res.Cause, errNotTried) || errors.Is(res.Cause, mail.ErrDraftUnread) || humanVerificationAsked(res.Cause) ||
		mailDenied(res.Cause) || api.SessionWide(ctx, res.Cause)
}

// mailDenied reports whether err is Proton's answer to a session without the mail
// scope, which only another login gives.
func mailDenied(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Status == http.StatusForbidden && ae.Code == api.CodeInsufficientScope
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
// ran out during the send, it is read back here on base (as sendReply). resumed: a
// draft it could not try to send is left for the next try.
func (l *Local) sendInvitation(base, ctx context.Context, account string, run *store.InviteRun, i int, book *guestBook, resumed bool) mail.Result {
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
		return l.resolveDraft(base, account, e.DraftID, e.SendAt)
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
	var unread error
	for i := range run.Emails {
		if !unsettled(run.Emails[i]) {
			continue
		}
		if res, _ := l.settleEmail(ctx, ctx, w.account, run, i, &guestBook{}, true, nil); unsettled(run.Emails[i]) {
			unread = cmp.Or(unread, res.Cause)
		}
	}
	l.sayOutcomes(ctx, run)
	if run.Step == store.InviteStepWritten {
		l.endWritten(ctx, w, run, unread)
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
// write that fails, or an email whose outcome is not known, keeps it. One that a
// change made in Proton overtook is not made (endOvertaken).
func (l *Local) recordInvited(ctx context.Context, w *write, run *store.InviteRun, book guestBook) {
	var overtaken overtakenError
	switch err := l.writeInvited(ctx, w, run, book); {
	case err == nil:
		l.sayReplaced(ctx, run)
		l.endWritten(ctx, w, run, nil)
	case errors.As(err, &overtaken):
		l.endOvertaken(ctx, w, run, overtaken.now)
	case errors.Is(err, errMeetingGone):
		l.sayUnrecorded(ctx, run, err)
		l.endRun(ctx, w, run)
	default:
		l.notRecorded(ctx, run, err)
	}
}

// notRecorded keeps run, whose emails are over and whose write failed for err.
func (l *Local) notRecorded(ctx context.Context, run *store.InviteRun, err error) {
	l.sayUnrecorded(ctx, run, err)
	l.postponeRun(ctx, run, store.InviteStepTold, err)
}

// sayUnrecorded tells the log and the activity that Proton does not hold what the
// guests of run were told, for err: once, whatever the number of tries, and at
// its end.
func (l *Local) sayUnrecorded(ctx context.Context, run *store.InviteRun, err error) {
	over := errors.Is(err, errMeetingGone)
	l.serveLog().Warn("the guests of a meeting were told, and the change is not in Proton", "calendar", run.CalendarID,
		"cause", inviteCause(err), "error", unclassified(err), "over", over)
	if (!run.Unrecorded || over) && ctx.Err() == nil {
		l.noteInvites(ctx, run.CalendarID, l.inviteEntry(run.Title, store.ActivityInvitationNotRecorded, nil, inviteCause(err)))
		run.Unrecorded = true
	}
}

// endWritten ends run, which Proton holds, unless an email of it is unsettled:
// unread is why it could not be read back, nil when it was not asked.
func (l *Local) endWritten(ctx context.Context, w *write, run *store.InviteRun, unread error) {
	if slices.ContainsFunc(run.Emails, unsettled) {
		l.postponeRun(ctx, run, store.InviteStepWritten, unread)
		return
	}
	l.endRun(ctx, w, run)
}

func (l *Local) endRun(ctx context.Context, w *write, run *store.InviteRun) {
	if err := l.removeRun(ctx, run); err != nil {
		w.log.Warn("a meeting's save that is over could not be dropped from the journal", "calendar", w.calID)
	}
	l.forgetNotTold(ctx, w, run.UID, run)
}

// writeInvited writes run's Body, or deletes its meeting, over the rows as
// Proton holds them now: nobody is told anything, the guests dropped
// are left out, and an answer given since they were told stays. nil when Proton
// holds it, already or from now on; errMeetingGone when there is nothing to
// write it to, and overtakenError when somebody changed the meeting there with what
// is as new for its guests. book is runInvite's: what it needs of the guests is in it, looked up
// before (lookUpGuests, lookUpAgain), as a crowd would outlast the budget here. The
// calendar's lock is held (w).
func (l *Local) writeInvited(ctx context.Context, w *write, run *store.InviteRun, book guestBook) error {
	ctx = WithAccountURL(ctx)
	pre, cancel := l.inviteBudget(ctx, "write", l.preSendBudget())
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
	if run.Replaced { // else a write whose answer is lost would never be said to replace it
		if err := l.advanceRun(ctx, run, func(*store.InviteRun, *store.InviteLog) {}); err != nil {
			w.log.Warn("that a meeting's save replaces a change made in Proton could not be recorded", "calendar", w.calID)
		}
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
	var overtaken error // planError would not let it through
	unchanged := func(g Group, body ical.Incoming) error {
		newer, older, strayed := changedInProton(run, g, body)
		switch {
		case newer:
			overtaken = overtakenError{seenOf(g)}
		case older:
			run.Replaced, run.Strayed = true, strayed
		}
		return overtaken
	}
	switch {
	case err != nil:
		return g, p, err
	case !st.live && run.Body == nil:
		return st.group, p, nil
	case !st.live:
		return g, p, errMeetingGone
	case run.Body == nil:
		p, err = l.plan(w, st.group, func(g Group, _ *calendar.Access) (WritePlan, error) {
			if err := unchanged(withoutPersonal(g), ical.Incoming{}); err != nil {
				return WritePlan{}, err
			}
			return PlanDelete(g)
		})
		return st.group, p, cmp.Or(overtaken, err)
	}
	body, err := ical.ParseJournalled(run.Body)
	if err != nil {
		return g, p, planFault()
	}
	var told InviteWrite // what of it the journal keeps
	told.Statuses, told.Deleted = run.Statuses, run.Deleted
	if run.Cancelled != nil {
		evs, err := eventsOf(run.Cancelled)
		if err != nil || len(evs) != 1 {
			return g, p, planFault()
		}
		told.Cancelled = &evs[0]
	}
	out := dropped(run)
	body = withoutGuests(body, out)
	for _, e := range run.Emails { // the guests who may be given a row's key
		if !needsKeys(run, e) {
			continue
		}
		to := slices.DeleteFunc(slices.Clone(e.To), func(email string) bool { return containsFold(out, email) })
		if err := l.completeBook(ctx, w.account, to, book); err != nil {
			return g, p, err
		}
	}
	p, err = l.planWith(ctx, w, run.UID, st.group, true, true, book.canon(), func(g Group, d Defaults) (WritePlan, error) {
		if err := unchanged(g, body); err != nil {
			return WritePlan{}, err
		}
		d = told.defaults(d)
		d.GuestKey = func(email string) *crypto.KeyRing {
			if rcp := book.recipients[strings.ToLower(email)]; rcp.Internal {
				return rcp.Key
			}
			return nil
		}
		return PlanTold(g, body, d)
	})
	return st.group, p, cmp.Or(overtaken, err)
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
