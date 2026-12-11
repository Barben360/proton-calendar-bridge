package service

// Finishing the unfinished answers during Serve (design §6.4): answerLoop
// takes each from the step answers.sealed holds (answers.go), or ends it
// when it no longer holds.

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// startAnswers runs answerLoop until ctx ends or the returned function is
// called, which waits for its end.
func (l *Local) startAnswers(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.answerLoop(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// answerLoop finishes the unfinished answers (settleAnswers): all of them
// first, whatever their next try, since they are those of before Serve; then
// each at its next try. It sleeps until the earliest one, or for good when
// there is none; an answer that ends wakes it (wakeAnswers).
func (l *Local) answerLoop(ctx context.Context) {
	for all := true; ; all = false {
		l.settleAnswers(ctx, all)
		if ctx.Err() != nil {
			return
		}
		wait := l.nextAnswer()
		var tick <-chan time.Time
		stop := func() bool { return true }
		switch {
		case l.answerTick != nil:
			tick = l.answerTick(wait)
		case wait > 0:
			t := time.NewTimer(wait)
			tick, stop = t.C, t.Stop
		}
		select {
		case <-tick:
		case <-l.answerWake:
		case <-ctx.Done():
		}
		stop()
	}
}

// nextAnswer is how long until the earliest next try, 0 when no answer is
// unfinished. One that is due still, its postponement not recorded, waits
// like a first failure; a log that cannot be read, an hour.
func (l *Local) nextAnswer() time.Duration {
	log, err := l.answers.Load()
	if err != nil {
		l.serveLog().Warn("the unfinished answers cannot be read", "error_class", errorClass(storeError(err, l.keyFile())))
		return time.Hour
	}
	if len(log.Intents) == 0 {
		return 0
	}
	first := slices.MinFunc(log.Intents, func(a, b store.AnswerIntent) int { return a.NextTry.Compare(b.NextTry) })
	if wait := first.NextTry.Sub(l.o.Now()); wait > 0 {
		return wait
	}
	return answerBackoff(0)
}

// wakeAnswers makes answerLoop look at the unfinished answers again.
func (l *Local) wakeAnswers() {
	select {
	case l.answerWake <- struct{}{}:
	default:
	}
}

// settleAnswers takes each unfinished answer that is due (all: every one, as
// when the switch is off) one step of the way further, or ends it
// (resumeAnswer). Each runs on its own turn: one that cannot go on, or that
// makes pcb panic, is tried again later and holds up no other. It returns
// early when ctx ends (Serve stops), the answer in progress left as it is.
func (l *Local) settleAnswers(ctx context.Context, all bool) {
	log, err := l.answers.Load()
	if err != nil {
		return // nextAnswer says so
	}
	if on, err := l.answersSwitch(); err == nil && !on {
		all = true
	}
	for _, in := range log.Intents {
		if ctx.Err() != nil {
			return
		}
		if all || !l.o.Now().Before(in.NextTry) {
			l.settleAnswer(ctx, in.ID, all)
		}
	}
}

// settleAnswer is settleAnswers for the answer id, read again once it has
// its turn: the answer that had it may have ended it, or postponed it.
func (l *Local) settleAnswer(ctx context.Context, id string, all bool) {
	unlock, err := l.lockAnswers(ctx)
	if err != nil {
		return
	}
	defer unlock()
	in, err := l.intentByID(id)
	if err != nil || in == nil || !all && l.o.Now().Before(in.NextTry) {
		return
	}
	step := in.Step
	err = serveGuarded(l.serveLog(), "an unfinished answer", func() error { return l.resumeAnswer(ctx, in) })
	if err != nil && ctx.Err() == nil {
		l.retryAnswer(ctx, in, step, err)
	}
}

// retryAnswer postpones in after one more failed try, which began at step.
// The activity gets an entry only for what the try changed: its email may
// have left, or it left and its status waits.
func (l *Local) retryAnswer(ctx context.Context, in *store.AnswerIntent, step store.AnswerStep, cause error) {
	detail := answerCause(cause)
	l.serveLog().Warn("an unfinished answer could not be finished", "calendar", in.CalendarID, "step", in.Step, "cause", detail)
	var entry *store.ActivityEntry
	if in.Step != step && in.Step == store.StepSending {
		entry = l.activity(*in, store.ActivityReplyOutcomeUnknown, detail)
	}
	if in.Step != step && in.Step == store.StepSent {
		entry = l.activity(*in, store.ActivityStatusPending, detail)
	}
	err := l.advanceAnswer(ctx, in, entry, func(n *store.AnswerIntent) {
		n.Attempts++
		n.NextTry = l.o.Now().Add(answerBackoff(n.Attempts))
	})
	if err != nil {
		l.serveLog().Warn("an unfinished answer's next try could not be recorded", "calendar", in.CalendarID)
	}
}

// resumeAnswer goes on with in from the step it is at. It ends in, with its
// activity entry, when Proton holds the answer (status-recorded), when the
// answer no longer holds (dropAnswer: the switch is off, the event ended,
// what standing says), or when its email did not leave and will not
// (reply-not-sent). Any other failure is returned: the answer is to be tried
// again. answerMu is held.
func (l *Local) resumeAnswer(ctx context.Context, in *store.AnswerIntent) error {
	// Serve's account, still the one logged in: else its switch and its rows
	// are not this state.json's.
	if err := l.onWriter(func(*cache.Cache, *served) error { return nil }); err != nil {
		return err
	}
	if entry, ok := l.answerDone[in.ID]; ok {
		return l.answerRecorded(ctx, *in, entry)
	}
	on, err := l.answersSwitch()
	switch {
	case err != nil:
		return err
	case !on:
		return l.dropAnswer(ctx, *in, dropSwitchOff)
	case !in.Ends.IsZero() && !l.o.Now().Before(in.Ends):
		return l.dropAnswer(ctx, *in, dropEnded)
	}
	if in.Step != store.StepSent {
		if ended, err := l.resumeReply(ctx, in); err != nil || ended {
			return err
		}
	}
	rec, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	drop, err := l.recordAnswer(rec, in)
	switch {
	case err != nil:
		return err
	case drop != "":
		return l.dropAnswer(ctx, *in, drop)
	}
	return l.answerRecorded(ctx, *in, l.activity(*in, store.ActivityStatusRecorded, ""))
}

// resumeReply takes in, not at StepSent yet, there: the upgrade and the
// email it still needs, or, from StepSending on, the read back of its draft
// alone. Nothing is sent when the row shows the answer already: it was given
// elsewhere, where the organizer was told. ended: in was ended. An error
// leaves it to a later try.
func (l *Local) resumeReply(ctx context.Context, in *store.AnswerIntent) (ended bool, err error) {
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	var s standing
	w, err := l.beginWrite(pre, in.CalendarID)
	if err != nil {
		s.drop, err = calendarGone(err)
	} else {
		defer w.unlock()
		s, err = l.standing(pre, w, *in)
	}
	if err != nil {
		return false, err
	}
	sends := !in.NoReply && in.Step != store.StepSending
	switch {
	case s.drop != "":
	case sends && !strings.EqualFold(s.now.Organizer, in.To):
		s.drop = dropChanged
	case sends && s.keyless:
		s.drop = dropKeyless
	}
	if s.drop != "" {
		if w != nil {
			w.unlock()
		}
		return true, l.dropAnswer(ctx, *in, s.drop)
	}
	if in.Step == store.StepSending {
		w.unlock()
		return l.replyResumed(ctx, in, l.resolveReply(ctx, w.account, *in))
	}

	run, cancelRun := context.WithTimeout(ctx, cmp.Or(l.answerSend, sendBudget))
	defer cancelRun()
	recorded := s.now.Previous == s.now.Answer.Status()
	if s.now.Upgrade && !recorded {
		if err := l.upgradeInvitation(run, w, rowOf(s.group, in.EventID), in.From); err != nil {
			var ae *api.Error
			if errors.As(err, &ae) && !api.SessionWide(run, err) && !humanVerificationAsked(err) {
				return true, l.endNotSent(ctx, *in, mail.Result{Cause: err, DraftLeft: in.DraftID != ""})
			}
			return false, err
		}
		if err := l.advanceAnswer(ctx, in, nil, func(n *store.AnswerIntent) {
			if n.Step == store.StepPrepared {
				n.Step = store.StepUpgraded
			}
		}); err != nil {
			return false, err
		}
	}
	w.unlock() // the mail calls touch no calendar
	switch {
	case in.NoReply:
	case !recorded:
		if wait := l.answerRate.wait(l.o.Now()); wait > 0 {
			return false, tooManyAnswers(wait)
		}
		rcp, err := l.recipient(run, in.To)
		if err != nil {
			return false, err
		}
		return l.replyResumed(ctx, in, l.sendReply(run, w.account, in, s.now.Event, rcp))
	case in.DraftID != "":
		if res := l.discardDraft(ctx, w.account, *in); res.Outcome != mail.OutcomeNotSent {
			return l.replyResumed(ctx, in, res)
		}
	}
	return false, l.advanceAnswer(ctx, in, nil, func(n *store.AnswerIntent) { n.Step, n.NoReply = store.StepSent, true })
}

// replyResumed goes on after the send or the read back of a resumed answer.
// Sent, in is at StepSent, its status to be written. Not sent, in is ended,
// unless nothing was decided for good: its draft could not be read, or no
// draft was made and the cause may pass.
func (l *Local) replyResumed(ctx context.Context, in *store.AnswerIntent, res mail.Result) (ended bool, err error) {
	switch res.Outcome {
	case mail.OutcomeSent:
		if err := l.advanceAnswer(ctx, in, l.activity(*in, store.ActivityReplySent, ""), func(n *store.AnswerIntent) { n.Step = store.StepSent }); err != nil {
			l.serveLog().Warn("an answer's step could not be recorded", "calendar", in.CalendarID, "step", store.StepSent)
		}
		return false, nil
	case mail.OutcomeUnknown:
		return false, cmp.Or(res.Cause, outcomeUnknown())
	case mail.OutcomeNotSent:
	}
	again := errors.Is(res.Cause, errNotTried) || errors.Is(res.Cause, mail.ErrDraftUnread) ||
		in.DraftID == "" && api.SessionWide(ctx, res.Cause) && !errors.Is(res.Cause, mail.ErrAmbiguous)
	if again {
		return false, res.Cause
	}
	return true, l.endNotSent(ctx, *in, res)
}

// discardDraft deletes the draft of in, which was never sent (StepDrafted),
// and says what it found: mail.Resolve with no grace to wait for.
func (l *Local) discardDraft(ctx context.Context, account string, in store.AnswerIntent) mail.Result {
	in.SendAt = time.Time{}
	return l.resolveReply(ctx, account, in)
}

// dropAnswers ends every unfinished answer (dropAnswer), in Serve or not: the
// switch is turned off. It waits for its turn on ctx, so an answer being
// given finishes first. The drafts left are looked at within
// readBackTimeout in all.
func (l *Local) dropAnswers(ctx context.Context, reason string) error {
	unlock, err := l.lockAnswers(ctx)
	if err != nil {
		l.wakeAnswers() // answerLoop reads the switch too
		return l.fail(err)
	}
	defer unlock()
	log, err := l.answers.Load()
	if err != nil {
		return storeError(err, l.keyFile())
	}
	ctx, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	var errs []error
	for _, in := range log.Intents {
		errs = append(errs, l.dropAnswer(ctx, in, reason))
	}
	return errors.Join(errs...)
}

// dropAnswer ends in, whose answer is not wanted any more, with one
// answer-dropped entry: reason, and what became of its reply. A draft that
// was never sent is deleted; one whose send was called is read back once,
// and deleted only past the send's grace (mail.Resolve). Best effort: in
// ends whatever Proton says. answerMu is held.
func (l *Local) dropAnswer(ctx context.Context, in store.AnswerIntent, reason string) error {
	if entry, ok := l.answerDone[in.ID]; ok {
		return l.answerRecorded(ctx, in, entry)
	}
	reply := "no reply was sent"
	switch {
	case in.Step == store.StepSent && !in.NoReply:
		reply = "the reply had left"
	case in.Step == store.StepSent || in.DraftID == "":
	default:
		st, _ := store.LoadState(l.o.Dirs.State) // at worst no account: nothing is read
		var res mail.Result
		if in.Step == store.StepSending {
			res = l.resolveReply(ctx, st.AccountID, in)
		} else {
			res = l.discardDraft(ctx, st.AccountID, in)
		}
		switch {
		case res.Outcome == mail.OutcomeSent:
			reply = "the reply had left"
		case res.Outcome == mail.OutcomeNotSent:
		case in.Step == store.StepSending:
			reply = "the reply may have left"
		default:
			reply = "no reply was sent, but its draft may still be in Proton Mail"
		}
	}
	l.serveLog().Info("an unfinished answer was dropped", "calendar", in.CalendarID, "step", in.Step, "reason", reason, "reply", reply)
	return l.removeIntent(ctx, in, l.activity(in, store.ActivityAnswerDropped, reason+"; "+reply))
}
