package service

// Finishing the saves of meetings left in the journal (design
// 2026-12-20-invites §8): a crash, a lost answer or a write that failed leaves a
// run there, and inviteLoop takes it from its step (runInvite), or gives it up.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// When a run is given up (ruling R36): it must not hold up its meeting for ever.
const (
	giveUpRefusals = 4  // of its write, for good
	giveUpTries    = 26 // of one step, that Proton answered: about a day (answerBackoff)
)

// startInvites runs inviteLoop until ctx ends or the returned function is
// called, which waits for its end.
func (l *Local) startInvites(ctx context.Context) func() { return startLoop(ctx, l.inviteLoop) }

// inviteLoop finishes the runs in the journal: all of them first, whatever their
// next try, since they are those of before Serve; then each at its next try. It
// sleeps until the earliest one, or for good when there is none (an account that
// never invited anybody has no journal, and nothing is opened); wakeInvites ends
// the sleep.
func (l *Local) inviteLoop(ctx context.Context) {
	if l.inviteHeld {
		return
	}
	for all := true; ; all = false {
		l.settleInvites(ctx, all)
		if ctx.Err() != nil {
			return
		}
		rest(ctx, l.nextInvite(), l.inviteTick, l.inviteWake)
	}
}

// wakeInvites makes inviteLoop look at the journal again.
func (l *Local) wakeInvites() {
	select {
	case l.inviteWake <- struct{}{}:
	default:
	}
}

// nextInvite is nextAnswer for the runs in the journal, but those given up.
func (l *Local) nextInvite() time.Duration {
	log, err := l.invites.Load()
	if err != nil {
		l.serveLog().Warn("the unfinished saves of meetings with guests cannot be read", "error_class", errorClass(storeError(err, l.keyFile())))
		return time.Hour
	}
	var next time.Time
	for _, r := range log.Runs {
		if r.GivenUp.IsZero() && (next.IsZero() || r.NextTry.Before(next)) {
			next = r.NextTry
		}
	}
	if next.IsZero() {
		return 0
	}
	if wait := next.Sub(l.o.Now()); wait > 0 {
		return wait
	}
	return answerBackoff(0)
}

// settleInvites takes each run that is due or asked for (askInvite; all: every
// one) as far as it goes. Each has a turn of its own, so that a save waits for one
// at most, and one that fails or makes pcb panic holds up no other. It returns
// early when ctx ends (Serve stops): the run in progress stops at its next step.
func (l *Local) settleInvites(ctx context.Context, all bool) {
	log, err := l.invites.Load()
	if err != nil {
		return // nextInvite says so
	}
	if len(log.Runs)+len(log.NotTold) > 0 && l.invitesOff() {
		if err := l.dropNotTold(ctx); err != nil { // the switch could not (Hub.SetInvites)
			l.serveLog().Warn("the invites switch is off but the guests not told could not be forgotten", "error_class", errorClass(err))
		}
	}
	for _, r := range log.Runs {
		if ctx.Err() != nil {
			return
		}
		if r.GivenUp.IsZero() && (all || l.inviteAsks.has(r.ID) || !l.o.Now().Before(r.NextTry)) {
			l.settleInvite(ctx, r.ID, all)
		}
	}
}

// settleInvite is settleInvites for the run id, read again once it has the
// account's turn: the save that had it may have ended or postponed it. A try that
// was only asked for changes nothing to the schedule (inviteTry).
func (l *Local) settleInvite(ctx context.Context, id string, all bool) {
	unlock, err := l.lockAnswers(ctx)
	if err != nil {
		return
	}
	defer unlock()
	asked, byPass := l.inviteAsks.take(id)
	run := l.runByID(id)
	if run == nil {
		return
	}
	due := all || !l.o.Now().Before(run.NextTry)
	if !due && !asked {
		return
	}
	t := &inviteTry{asked: !due, byPass: byPass && !due, passed: l.inviteAsks.passedSince(run)}
	ctx = withTry(ctx, t)
	defer func() { l.inviteAsks.tried(id, t, l.o.Now()) }()
	err = serveGuarded(l.serveLog(), "an unfinished save of a meeting", func() error { return l.resumeInvite(ctx, run) })
	t.hung = t.hung || waitedOut(ctx, err)
	if err == nil || ctx.Err() != nil {
		return
	}
	// What failed before the run could say when to try again: its calendar's
	// lock or keys, or a bug of pcb's.
	if left := l.runByID(id); left != nil && !left.NextTry.After(l.o.Now()) {
		l.serveLog().Warn("an unfinished save of a meeting could not be taken up", "calendar", left.CalendarID, "step", left.Step,
			"cause", inviteCause(err), "error", unclassified(err))
		l.postponeRun(ctx, left, left.Step, err)
	}
}

// runByID is the run id of the journal, nil when it is over, given up, or cannot
// be read.
func (l *Local) runByID(id string) *store.InviteRun {
	log, err := l.invites.Load()
	if err != nil {
		return nil
	}
	for _, r := range log.Runs {
		if r.ID == id && r.GivenUp.IsZero() {
			return &r
		}
	}
	return nil
}

// resumeInvite goes on with run, left in the journal, from its step (runInvite,
// whose error it returns). The account's turn (answerMu) is held; the calendar's
// lock is taken here, as a save does.
func (l *Local) resumeInvite(ctx context.Context, run *store.InviteRun) error {
	// Serve's account, still the one logged in: else its journal is not this one.
	account := ""
	if err := l.onWriter(func(_ *cache.Cache, s *served) error { account = s.account; return nil }); err != nil {
		return err
	}
	book, err := l.lookUpAgain(ctx, account, run)
	if err != nil && run.Step == store.InviteStepTold {
		l.notRecorded(ctx, run, err)
		return err
	} // else its emails are tried all the same: they know what a failed lookup means
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, err := l.beginWrite(pre, run.CalendarID)
	if errors.Is(err, ErrNoSuchCalendar) {
		return l.endWithoutCalendar(ctx, run)
	}
	if err != nil {
		return err
	}
	defer w.unlock()
	return l.runInvite(ctx, w, run, InviteWrite{}, book)
}

// lookUpAgain is lookUpGuests for run, left in the journal: how the emails still to
// be sent are sealed, and the keys its write gives. Like it, it has a budget of its
// own, and comes before the calendar's lock is taken (ruling R46). With an error,
// book says nothing.
func (l *Local) lookUpAgain(ctx context.Context, account string, run *store.InviteRun) (book guestBook, err error) {
	if run.Step != store.InviteStepTold && (run.Step != store.InviteStepSending || !mayBeOut(run)) {
		return book, nil
	}
	budget := lookupBudgets * l.preSendBudget()
	look, cancel := l.inviteBudget(ctx, "lookups", budget)
	defer cancel()
	var emails []string
	for _, e := range run.Emails {
		dropped := e.Kind == store.InviteEmailInvitation && e.Outcome == store.InviteOutcomeNotSent
		if run.Step == store.InviteStepSending && notCalled(e) || run.Body != nil && needsKeys(run, e) && !dropped {
			emails = append(emails, e.To...)
		}
	}
	err = l.completeBook(look, account, emails, &book)
	return book, l.unsentWithin(ctx, look, budget, run.CalendarID, err)
}

// errCalendarGone is why a run ends whose calendar the account no longer has.
var errCalendarGone = errors.New("its calendar is no longer in the Proton account")

// endWithoutCalendar ends run, whose calendar is gone and its meeting with it:
// nothing more is sent, a draft left is deleted, and the activity says what
// became of its guests.
func (l *Local) endWithoutCalendar(ctx context.Context, run *store.InviteRun) error {
	st, _ := store.LoadState(l.o.Dirs.State) // at worst no account: nothing is read
	for i, e := range run.Emails {
		if e.Outcome != store.InviteOutcomeDrafted {
			continue
		}
		res, later := l.stopDraft(ctx, st.AccountID, e.DraftID, errCalendarGone)
		if later != nil {
			return later
		}
		if res.Outcome == mail.OutcomeSent {
			run.Emails[i].Outcome = store.InviteOutcomeSent
		}
	}
	l.serveLog().Warn("the save of a meeting ends: its calendar is no longer in the Proton account", "calendar", run.CalendarID, "step", run.Step)
	l.sayOutcomes(ctx, run)
	l.noteInvites(ctx, run.CalendarID, l.leftEntry(run, errCalendarGone.Error()))
	return l.updateInvites(ctx, func(log *store.InviteLog) error {
		keepCancelled(run, log)
		endRuns(log, func(r store.InviteRun) bool { return r.ID == run.ID })
		return nil
	})
}

// stopDraft is giveUpDraft for a run taken up, for cause: later is why the draft
// could not be looked at yet, when Proton was not reached.
func (l *Local) stopDraft(ctx context.Context, account, draftID string, cause error) (res mail.Result, later error) {
	res = mail.Result{Outcome: mail.OutcomeNotSent, DraftID: draftID, Cause: cause}
	if draftID == "" {
		return res, nil
	}
	draft := l.resolveDraft(ctx, account, draftID, time.Time{})
	switch {
	case draft.Outcome == mail.OutcomeSent:
		return draft, nil
	case draft.Outcome == mail.OutcomeNotSent:
		return res, nil
	case unreached(ctx, draft.Cause):
		return res, draft.Cause
	}
	res.DraftLeft, res.DeleteErr = true, draft.Cause
	return res, nil
}

// leaveOutLost takes the guests Proton cannot send to by now out of run's email i,
// which one of them must not keep from the others: they are an email of their
// own that did not leave, so not told or, being added, not invited. A draft made
// for all is deleted, and another is made; it may turn out sent, from Proton Mail:
// that is sent, else the zero value. An error is Proton that could not be asked.
func (l *Local) leaveOutLost(ctx context.Context, account string, run *store.InviteRun, i int, book *guestBook) (sent mail.Result, err error) {
	e := run.Emails[i]
	if err := l.completeBook(ctx, account, e.To, book); err != nil {
		return sent, errors.Join(errNotTried, err)
	}
	reached, lost := []string{}, []string{}
	for _, email := range e.To {
		if book.unreachable[strings.ToLower(email)] {
			lost = append(lost, email)
		} else {
			reached = append(reached, email)
		}
	}
	if len(lost) == 0 || len(reached) == 0 { // none left: sendInvitation says so
		return sent, nil
	}
	if res, later := l.stopDraft(ctx, account, e.DraftID, mail.ErrUnreachable); later != nil || res.Outcome == mail.OutcomeSent {
		return res, later
	}
	err = l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		r.Emails[i].To, r.Emails[i].DraftID, r.Emails[i].Outcome = reached, "", ""
		r.Emails = append(r.Emails, store.InviteEmail{Kind: e.Kind, To: lost, RecurrenceID: e.RecurrenceID, NoRow: e.NoRow, Ends: e.Ends,
			Outcome: store.InviteOutcomeNotSent, Why: skippedDetail})
	})
	if err != nil {
		l.serveLog().Warn("the guests of a meeting Proton cannot send to could not be recorded", "calendar", run.CalendarID)
	}
	return sent, nil
}

// triesAnew forgets the failed tries of r: it goes on to another step.
func triesAnew(r *store.InviteRun) { r.Attempts, r.Refused, r.Unreached, r.Offline = 0, 0, 0, false }

// unreached reports whether err, of a call of a run's, says nothing against it:
// Proton was not reached (offline, no session, no keys, pcb stopping, the calendar
// busy), or answered that the email may still leave. Not so what a person must
// give: a permission, a human verification. Whether the try counts is
// inviteTry.failed's to say.
func unreached(ctx context.Context, err error) bool {
	switch {
	case err == nil, ctx.Err() != nil, errors.Is(err, mail.ErrUnsentYet), errors.Is(err, errKeysGone), errors.Is(err, api.ErrNotSent),
		errors.Is(err, ErrCalendarPending), errors.Is(err, ErrNotServing),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.Is(err, ErrHumanVerification):
		return false
	}
	class := errorClass(err)
	return class == classNetwork || class == classSession
}

// lastTry reports whether err, of a try of run, makes it the last (giveUpTries).
func lastTry(ctx context.Context, run *store.InviteRun, err error) bool {
	t := tryOf(ctx)
	counts, _ := t.failed(ctx, err)
	return counts && !t.asked && run.Attempts >= giveUpTries-1
}

// postponeRun keeps run at step, to be taken up after the backoff, or gives it up
// (giveUpRun): cause is why it could not go on, nil when nothing was tried. Once
// its meeting is over it is given up, whatever the cause: nobody needs it any more.
// When ctx has ended pcb is stopping: the try does not count, and the next start
// goes on. Nor does one that was only asked for, or that Proton answered nothing of
// (inviteTry.failed).
func (l *Local) postponeRun(ctx context.Context, run *store.InviteRun, step store.InviteStep, cause error) {
	last, t := false, tryOf(ctx)
	counts, offline := t.failed(ctx, cause)
	t.hung = waitedOut(ctx, cause)
	err := l.advanceRun(ctx, run, func(r *store.InviteRun, _ *store.InviteLog) {
		again := r.Step == step
		if !again {
			triesAnew(r)
		}
		r.Step = step
		if ctx.Err() != nil {
			return
		}
		r.Offline = offline
		last = !r.Ends.IsZero() && r.Over(l.o.Now())
		if again && t.asked {
			return
		}
		if !t.lost {
			// It asked for no draft, so the next try may, whoever asks for it: this
			// computer may be offline each time the schedule is due.
			for i := range r.Emails {
				r.Emails[i].Unanswered = false
			}
		}
		r.Tried = l.o.Now()
		r.NextTry = l.o.Now().Add(answerBackoff(r.Attempts + r.Unreached))
		if !counts {
			r.Unreached++
			return
		}
		r.Attempts++
		var refused *WriteRefusal
		if step == store.InviteStepTold && errors.As(cause, &refused) {
			r.Refused++
		}
		last = last || r.Attempts >= giveUpTries || r.Refused >= giveUpRefusals
	})
	if err != nil {
		l.serveLog().Warn("the next try of a meeting's save could not be recorded", "calendar", run.CalendarID, "step", step)
	}
	if last {
		l.giveUpRun(ctx, run, cause)
	}
}

// giveUpRun stops trying run, for cause: the activity says so, and it stays in
// the journal, marked, for Health to show, until its guests hold what Proton does
// (recordGivenUp, reviewGivenUp) or the meeting is over. With invites off, or once
// the meeting is over, nothing is left to say: it ends.
func (l *Local) giveUpRun(ctx context.Context, run *store.InviteRun, cause error) {
	l.serveLog().Warn("pcb stops trying to finish the save of a meeting with guests", "calendar", run.CalendarID, "step", run.Step,
		"cause", inviteCause(cause), "attempts", run.Attempts, "refused", run.Refused)
	l.noteInvites(ctx, run.CalendarID, l.leftEntry(run, inviteCause(cause)+"; pcb stopped trying"))
	now := l.o.Now()
	ev, _ := l.seenNow(context.WithoutCancel(ctx), run.CalendarID, run.UID) // at worst not known until a pass
	err := l.updateInvites(ctx, func(log *store.InviteLog) error {
		r := recordGivenUp(log, run.ID, ev, now)
		if r == nil {
			return errRunGone
		}
		if r.Over(now) || l.invitesOff() || len(r.Reached) == 0 && mayBeOut(r) { // the last: they hold what Proton does
			endRuns(log, func(x store.InviteRun) bool { return x.ID == run.ID })
		}
		return nil
	})
	if err != nil {
		l.serveLog().Warn("that the save of a meeting was given up could not be recorded", "calendar", run.CalendarID)
	}
}

// leftEntry is the activity entry of run, which ends or is given up for detail:
// what became of its guests, and what Proton holds.
func (l *Local) leftEntry(run *store.InviteRun, detail string) store.ActivityEntry {
	state, guests := inviteState(run)
	kind := store.ActivityInvitationNotSent
	switch state {
	case StageOutcomeUnknown:
		kind = store.ActivityInvitationOutcomeUnknown
		if run.Step == store.InviteStepWritten {
			detail += ": the guests may not have been told"
		} else {
			detail += ": the guests may have been told of a change your Proton calendar does not hold"
		}
	case StageNotRecorded:
		kind, guests = store.ActivityInvitationNotRecorded, nil
		detail += ": the guests were told of a change your Proton calendar does not hold"
	default:
		if len(run.Stubs) > 0 {
			detail += ": what pcb made to invite them may still be in your Proton calendar, without its guests"
		}
	}
	return l.inviteEntry(run.Title, kind, guests, detail)
}
