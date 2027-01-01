package service

// Running an answer to an invitation (design §6.3 and §6.4): Local.answer
// takes a planned answer (answerplan.go) through upgrade, REPLY email,
// attendee status and alarms, in that order, and says how it went. One
// answer of the account runs at a time (answerMu). Each step is recorded in
// answers.sealed before it is taken, so that what is left unfinished (pcb
// stopped, a send without an answer, a status Proton did not take) is
// finished later without a second email: an email that may have left is only
// ever read back (mail.Resolve), never sent again. answerLoop does that
// during Serve: at its start, then at each answer's next try.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The rate of an account's replies (design §6.4): beyond maxAnswers within
// answerWindow an answer is refused. A person never answers that fast; a
// looping client does.
const (
	maxAnswers   = 20
	answerWindow = time.Hour
)

// answersLogTimeout bounds one write of answers.sealed. It runs even when
// the caller gave up: what it records has happened, or is about to.
const answersLogTimeout = 10 * time.Second

// answerBackoff is how long an unfinished answer waits before its next try,
// after attempt failed ones (0-based: AnswerIntent.Attempts).
func answerBackoff(attempt int) time.Duration {
	waits := [...]time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}
	return waits[min(max(attempt, 0), len(waits)-1)]
}

// answerRate is the times of the account's replies within answerWindow,
// oldest first. It is in memory only: a restart forgets it.
type answerRate struct{ at []time.Time }

// wait is how long until one more reply is allowed, 0 when it is now.
func (r *answerRate) wait(now time.Time) time.Duration {
	r.at = slices.DeleteFunc(r.at, func(t time.Time) bool { return !now.Before(t.Add(answerWindow)) })
	if len(r.at) < maxAnswers {
		return 0
	}
	return r.at[0].Add(answerWindow).Sub(now)
}

func (r *answerRate) add(now time.Time) { r.at = append(r.at, now) }

// AnswerOutcome is what became of an answer that did not fail. Reply is
// "sent", or "none" when no email was to leave (NoReply, or the answer was
// recorded already). Recorded: Proton holds the answer. When it does not,
// Dropped tells what comes next: "" leaves the status write to the
// background; else pcb gave the answer up and will not record it, and
// Dropped is why, in the activity's words (dropEnded and the others).
type AnswerOutcome struct {
	Reply    string
	Recorded bool
	Dropped  string
}

// AnswerOutcome.Reply's values.
const (
	replySent = "sent"
	replyNone = "none"
)

func replyOf(noReply bool) string {
	if noReply {
		return replyNone
	}
	return replySent
}

// executeAnswer runs the answer of a PUT's plan and its alarm changes. It
// releases the PUT's write first: answer waits for its turn, which the
// calendar's lock must not delay, and takes the lock itself.
func (l *Local) executeAnswer(ctx context.Context, w *write, uid string, p planned) error {
	a := *p.Answer
	if err := l.routeAnswer(uid, &a); err != nil {
		return w.planError(err)
	}
	alarms := l.holdAlarms(w.calID, uid, p.Personal)
	defer l.releaseAlarms(alarms)
	w.unlock()
	a.Seen = true // p was planned on the version the client's PUT holds
	_, err := l.answer(ctx, w.calID, uid, a, alarms, "")
	return err
}

// waitingAlarms is the alarm changes of a PUT whose answer waits: no lock
// is held meanwhile, so newer ones may be saved, which take theirs out
// (alarmsReplaced). Local.alarmsMu guards writes. order is when they were
// saved, among those of the other answers that wait.
type waitingAlarms struct {
	calID, uid string
	writes     []PersonalWrite
	order      uint64
}

// holdAlarms records the alarm changes of an answer about to wait, until
// releaseAlarms. The calendar's lock is held, as it is for any save.
func (l *Local) holdAlarms(calID, uid string, writes []PersonalWrite) *waitingAlarms {
	h := &waitingAlarms{calID: calID, uid: uid, writes: slices.Clone(writes)}
	l.alarmsMu.Lock()
	defer l.alarmsMu.Unlock()
	l.alarmsHeld++
	h.order = l.alarmsHeld
	l.alarmsWaiting[h] = true
	return h
}

func (l *Local) releaseAlarms(h *waitingAlarms) {
	l.alarmsMu.Lock()
	defer l.alarmsMu.Unlock()
	delete(l.alarmsWaiting, h)
}

// alarmsOf is what is left of h, nil for a nil h.
func (l *Local) alarmsOf(h *waitingAlarms) []PersonalWrite {
	if h == nil {
		return nil
	}
	l.alarmsMu.Lock()
	defer l.alarmsMu.Unlock()
	return slices.Clone(h.writes)
}

// answer gives a to the invitation uid of calendar calID, with the alarm
// changes alarms (nil for none) and, in the email, comment. In order:
//
//  1. its turn (answerTurn): the account's one answer in progress. An equal
//     answer still unfinished sends nothing more (answerAgain); a different
//     one is waited for. The answers switch is then read again: turned off
//     meanwhile, nothing is sent (ErrPreconditionFailed);
//  2. unless NoReply, how to seal the email to its recipient, read before the
//     calendar's lock is taken: a slow answer holds up no sync nor write;
//  3. the rows, read again from Proton (answerNow): an answer settled while
//     this one waited may have upgraded the row, or recorded this very answer
//     (a client that repeats its PUT), which then sends nothing;
//  4. the rate (RefuseTooManyAnswers), NoReply answers aside, and for an
//     alias's event whether its rows can be written again;
//  5. the intent, recorded before any call that changes anything. From here
//     on the answer runs to its end even when the caller hangs up;
//  6. the upgrade of an auto-added row, the REPLY unless NoReply, then the
//     status, the exception rows' reset and the alarms (recordAnswer).
//
// A failure of step 3, or a preparation (1 to 3) out of time, is the error
// any write's is. Any other failure before the email leaves is
// RefuseReplyNotSent: the intent is dropped and nothing is recorded. An
// email that may have left is RefuseReplyOutcomeUnknown: the intent stays.
// Once it left, the answer succeeds: what could not be recorded stays in the
// intent, for answerLoop; an event that changed under it ends the answer
// (dropAnswer), its status not written: AnswerOutcome.Dropped, and without
// an email ErrPreconditionFailed too, since nothing was done at all.
func (l *Local) answer(ctx context.Context, calID, uid string, a AnswerWrite, alarms *waitingAlarms, comment string) (AnswerOutcome, error) {
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	unlock, pending, err := l.answerTurn(ctx, pre, calID, uid, a)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if unlock != nil {
		defer unlock()
	}
	switch on, err := l.answersSwitch(); {
	case err != nil:
		return AnswerOutcome{}, err
	case !on:
		return AnswerOutcome{}, preconditionFailed() // turned off since a was planned
	}
	if pending != nil {
		return l.answerAgain(ctx, *pending, alarms, unlock != nil, a.AlarmsOnChange)
	}

	var rcp mail.Recipient
	var lookupErr error // told once the answer is known to need its email
	if !a.NoReply {
		rcp, lookupErr = l.recipient(pre, a.recipient())
	}
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}
	defer w.unlock()
	recipient := a.recipient()
	a, group, err := l.answerNow(pre, w, uid, a)
	if err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}
	if !strings.EqualFold(a.recipient(), recipient) {
		return AnswerOutcome{}, preconditionFailed() // rcp is another person's
	}
	// From here to the intent the calendar's lock is held: alarms saved
	// before are out of these, and those saved after find the intent.
	personal := l.alarmsOf(alarms)
	if a.Previous == a.Answer.Status() {
		if a.AlarmsOnChange {
			personal = nil // no new answer: Proton's rule does not apply
		}
		if len(personal) > 0 {
			// A save of these alarms, as an alarm-only PUT is, but saved
			// when this answer's PUT was: they replace the older ones of the
			// answers that waited before it, not the newer ones of those
			// that came after it.
			if err = l.executePersonal(ctx, w, uid, recoloured(personal, group)); err == nil {
				l.alarmsReplaced(ctx, calID, uid, personal, alarms)
			}
		}
		return AnswerOutcome{Reply: replyNone, Recorded: err == nil}, err
	}
	if !a.NoReply {
		if wait := l.answerRate.wait(l.o.Now()); wait > 0 {
			return AnswerOutcome{}, tooManyAnswers(wait)
		}
	}
	if a.MailTo != "" { // no email for a status that could not be written
		if _, err := l.planStatuses(pre, w, uid, group, a.statuses()); err != nil {
			return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
		}
	}
	if err := l.sendable(pre); err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}

	run, cancelRun := context.WithTimeout(context.WithoutCancel(ctx), cmp.Or(l.answerSend, sendBudget))
	defer cancelRun()
	in := newIntent(calID, uid, a, personal, comment, l.o.Now())
	in.ProtonOrganizer = rcp.Internal && !in.Aliased()
	if err := l.updateAnswers(ctx, func(log *store.AnswerLog) error { log.Intents = append(log.Intents, in); return nil }); err != nil {
		return AnswerOutcome{}, err
	}
	l.answerFirst.Store(in.ID, true)
	defer l.answerFirst.Delete(in.ID) // from then on what it left is listed (Health.Answers)
	defer l.wakeAnswers()             // however it ends, answerLoop looks at what it left
	if lookupErr != nil {
		return AnswerOutcome{}, l.replyNotSent(ctx, &in, mail.Result{Cause: lookupErr})
	}
	if a.Upgrade {
		if err := l.upgradeInvitation(run, w, rowOf(group, a.MasterID), a.From); err != nil {
			return AnswerOutcome{}, l.replyNotSent(ctx, &in, mail.Result{Cause: err})
		}
		if err := l.advanceAnswer(ctx, &in, nil, func(n *store.AnswerIntent) { n.Step = store.StepUpgraded }); err != nil {
			return AnswerOutcome{}, l.replyNotSent(ctx, &in, mail.Result{Cause: err})
		}
	}
	w.unlock() // the mail calls touch no calendar: the syncer goes on meanwhile

	var sent *store.ActivityEntry
	if !a.NoReply {
		res := l.sendReply(run, w.account, &in, a.Event, rcp)
		switch res.Outcome {
		case mail.OutcomeSent:
		case mail.OutcomeUnknown:
			return AnswerOutcome{}, l.replyUnknown(ctx, &in, res)
		default:
			return AnswerOutcome{}, l.replyNotSent(ctx, &in, res)
		}
		sent = l.activity(in, store.ActivityReplySent, "")
	}
	if err := l.advanceAnswer(ctx, &in, sent, func(n *store.AnswerIntent) { n.Step = store.StepSent }); err != nil {
		// The intent keeps its earlier step: resuming it reads the draft
		// back, finds it sent and records the status again.
		l.serveLog().Warn("an answer's step could not be recorded", "calendar", calID, "step", store.StepSent)
	}
	out := AnswerOutcome{Reply: replyOf(a.NoReply)}
	rec, cancelRec := context.WithTimeout(context.WithoutCancel(ctx), readBackTimeout)
	defer cancelRec()
	switch got, err := l.recordAnswer(rec, &in); {
	case err != nil:
		l.answerPending(ctx, &in, err)
	case got.drop != "":
		out.Dropped = got.drop
		if err := l.dropAnswer(ctx, in, got.drop); err != nil {
			l.serveLog().Warn("an answer that no longer holds could not be dropped", "calendar", calID)
		}
		if a.NoReply {
			return out, preconditionFailed()
		}
	default:
		out.Recorded = true
		var entry *store.ActivityEntry // the reply's says enough, but for refused reminders
		if got.refused != nil {
			entry = l.recordedEntry(in, got.refused)
		}
		if err := l.answerRecorded(ctx, in, entry); err != nil {
			l.serveLog().Warn("a recorded answer could not be removed from the answers in progress", "calendar", calID)
		}
	}
	return out, nil
}

// lockAnswers takes answerMu and returns its release, or ctx's error when
// ctx ends first.
func (l *Local) lockAnswers(ctx context.Context) (func(), error) {
	release := func() { <-l.answerMu }
	select {
	case l.answerMu <- struct{}{}:
		return release, nil
	default:
	}
	select {
	case l.answerMu <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// answerTurn waits, on pre, until a may run: no other answer of the account
// is running, and none to the same invitation is unfinished. It returns
// answerMu's release. pending is the unfinished answer to the invitation
// when it is a's equal; unlock is then nil when the wait ended while
// another answer, pending itself or one to another event, was running. One
// that is not a's equal is first tried at once, whatever its next try
// (askAnswer): it may be over already, or need only Proton to be back. Still
// unfinished when pre ends, it is RefuseAnswerInFlight. answerLoop makes that
// try, not a: an email it starts is cut neither by a's caller hanging up nor
// by the end of pre, and a waits for it no longer than pre.
func (l *Local) answerTurn(ctx, pre context.Context, calID, uid string, a AnswerWrite) (unlock func(), pending *store.AnswerIntent, err error) {
	for asked := false; ; {
		unlock, lockErr := l.lockAnswers(pre)
		if lockErr != nil && ctx.Err() != nil {
			return nil, nil, l.fail(ctx.Err()) // the caller hung up
		}
		pending, err := l.intentOf(calID, uid)
		switch {
		case err != nil:
			if unlock != nil {
				unlock()
			}
			return nil, nil, err
		case pending != nil && equalAnswer(*pending, a), pending == nil && lockErr == nil:
			return unlock, pending, nil
		case lockErr != nil:
			return nil, nil, l.answerInFlight(pending)
		case !asked:
			asked = true
			l.askAnswer(pending.ID)
		}
		// Read while answerMu is held, as it is replaced: no removal is
		// missed.
		settled := l.answerSettled
		unlock()
		if l.answerWaiting != nil {
			l.answerWaiting()
		}
		select {
		case <-settled:
		case <-pre.Done():
			if ctx.Err() != nil {
				return nil, nil, l.fail(ctx.Err())
			}
			return nil, nil, l.answerInFlight(pending)
		}
	}
}

// equalAnswer reports whether the unfinished answer in says what a does: the
// same answer, from the same address, to the same version of the event (its
// SEQUENCE, and its times and recurrence when in keeps them), on a row that shows no other answer given elsewhere since (in would not be
// written over it, and a is the person's word on it). One recorded without
// an email does not stand for one that asks for it.
func equalAnswer(in store.AnswerIntent, a AnswerWrite) bool {
	return in.Answer == string(a.Answer) && strings.EqualFold(in.From, a.From) && in.Sequence == a.Sequence &&
		(in.Meeting == "" || in.Meeting == ical.SharedSignedDigest(a.Event)) &&
		(a.Previous == in.Previous || a.Previous == a.Answer.Status()) && (a.NoReply || !in.NoReply)
}

// answerAgain is an answer equal to the unfinished one in: no email. It
// succeeds once in's email left (or none was to), else its outcome is
// unknown. The alarms last sent are the ones to write: they replace in's
// when answerMu is held; when it is not, in is being recorded with its own,
// so other ones are RefuseAnswerInFlight. With onChange
// (AnswerWrite.AlarmsOnChange) a carries no alarms of its own but Proton's
// rule for a new answer, which a repeat is not: in's stay as they are,
// those the person saved since included.
func (l *Local) answerAgain(ctx context.Context, in store.AnswerIntent, alarms *waitingAlarms, held, onChange bool) (AnswerOutcome, error) {
	if in.Step != store.StepSent {
		return AnswerOutcome{}, outcomeUnknown()
	}
	same := onChange || slices.EqualFunc(in.Alarms, intentAlarms(l.alarmsOf(alarms)), func(x, y store.IntentAlarm) bool {
		return x.EventID == y.EventID && bytes.Equal(x.Notifications, y.Notifications)
	})
	switch {
	case same:
	case !held:
		return AnswerOutcome{}, l.answerInFlight(&in)
	default:
		// Read as the log is written: a save of newer ones takes its rows out
		// of alarms first, then out of the log.
		if err := l.advanceAnswer(ctx, &in, nil, func(n *store.AnswerIntent) { n.Alarms = intentAlarms(l.alarmsOf(alarms)) }); err != nil {
			return AnswerOutcome{}, err
		}
		delete(l.answerDone, in.ID) // these are still to be written
	}
	return AnswerOutcome{Reply: replyOf(in.NoReply)}, nil
}

// answerNow is a built again from the rows Proton holds now (refreshRows),
// its NoReply kept, and those rows. The cache alone would not do: it may
// miss the answer before this one (its rows could not be stored), and a
// second email would leave. An event gone meanwhile, or, when a.Seen, no
// longer the meeting answered (sameMeeting), is ErrPreconditionFailed: the
// client reads again.
func (l *Local) answerNow(ctx context.Context, w *write, uid string, a AnswerWrite) (AnswerWrite, cache.Group, error) {
	g, live, err := l.refreshRows(ctx, w, uid)
	if err != nil {
		return AnswerWrite{}, cache.Group{}, err
	}
	if !live {
		return AnswerWrite{}, cache.Group{}, preconditionFailed()
	}
	own := l.ownFor(uid) // before withKeys: it takes the keys' lock itself
	var now AnswerWrite
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		var err error
		if now, err = answerWriteFor(OpenGroup(g, k), a.Answer, a.From, own); err != nil {
			return w.planError(err)
		}
		return nil
	})
	if err != nil {
		return AnswerWrite{}, cache.Group{}, err
	}
	if a.Seen && !a.sameMeeting(now) {
		return AnswerWrite{}, cache.Group{}, preconditionFailed()
	}
	if err := l.routeAnswer(uid, &now); err != nil {
		return AnswerWrite{}, cache.Group{}, w.planError(err)
	}
	now.NoReply, now.AlarmsOnChange = a.NoReply, a.AlarmsOnChange
	return now, g, nil
}

// refreshRows reads the rows of the event uid again from Proton and stores
// them; live is false when Proton holds none. They are stored like any
// refresh's, their pins left as first seen: an answer sends no part, so a
// changed packet does not refuse it (preparePut), and stays untrusted.
func (l *Local) refreshRows(ctx context.Context, w *write, uid string) (g cache.Group, live bool, err error) {
	fresh, err := l.listRows(ctx, w, uid)
	if err != nil {
		return cache.Group{}, false, err
	}
	if err = l.fault("refresh"); err == nil {
		err = l.storeRows(ctx, w, uid, fresh)
	}
	if err != nil {
		return cache.Group{}, false, err
	}
	st, err := l.read(ctx, w, uid, "")
	return st.group, st.live, err
}

// rowOf is g's row id, the zero row when it has none.
func rowOf(g cache.Group, id string) cache.StoredRow {
	if i := slices.IndexFunc(g.Rows, func(r cache.StoredRow) bool { return r.ID == id }); i >= 0 {
		return g.Rows[i]
	}
	return cache.StoredRow{}
}

// recoloured is writes with each row's colour as g holds it now: an answer
// waits for its turn, its email and its retries, and the alarms must not
// put back a colour changed meanwhile.
func recoloured(writes []PersonalWrite, g cache.Group) []PersonalWrite {
	out := slices.Clone(writes)
	for i := range out {
		var f struct{ Color *string }
		if json.Unmarshal(rowOf(g, out[i].EventID).Raw, &f) != nil {
			continue // not among g's rows: as planned
		}
		out[i].Color = events.Null[string]()
		if f.Color != nil && *f.Color != "" {
			out[i].Color = events.Value(*f.Color)
		}
	}
	return out
}

// newIntent is the record of answer a, nothing called yet.
func newIntent(calID, uid string, a AnswerWrite, personal []PersonalWrite, comment string, now time.Time) store.AnswerIntent {
	in := store.AnswerIntent{
		ID: rand.Text(), CalendarID: calID, EventID: a.MasterID, UID: uid,
		Answer: string(a.Answer), Comment: comment, NoReply: a.NoReply, Sequence: a.Sequence, Previous: a.Previous,
		Meeting:    ical.SharedSignedDigest(a.Event),
		AttendeeID: a.AttendeeID, Upgrade: a.Upgrade, From: a.From, To: a.Organizer, Title: a.Title,
		MailFrom: a.MailFrom, MailTo: a.MailTo,
		Step: store.StepPrepared, Created: now, NextTry: now.Add(answerBackoff(0)), Ends: a.Ends, Alarms: intentAlarms(personal),
	}
	for _, x := range a.Exceptions {
		in.Exceptions = append(in.Exceptions, store.IntentAttendee(x))
	}
	return in
}

// intentAlarms is personal as an intent keeps it: the list, or null for the
// calendar's defaults (PersonalWrite.Defaults); a row's colour is read from
// the row when the alarms are written.
func intentAlarms(personal []PersonalWrite) []store.IntentAlarm {
	var out []store.IntentAlarm
	for _, p := range personal {
		out = append(out, store.IntentAlarm{EventID: p.EventID, Notifications: p.notifications()})
	}
	return out
}

// intentOf is the unfinished answer to the invitation uid of calendar
// calID, nil if none.
func (l *Local) intentOf(calID, uid string) (*store.AnswerIntent, error) {
	return l.findIntent(func(in store.AnswerIntent) bool { return in.CalendarID == calID && in.UID == uid })
}

// findIntent is the first unfinished answer is holds for, nil if none.
func (l *Local) findIntent(is func(store.AnswerIntent) bool) (*store.AnswerIntent, error) {
	log, err := l.answers.Load()
	if err != nil {
		return nil, storeError(err, l.keyFile())
	}
	if i := slices.IndexFunc(log.Intents, is); i >= 0 {
		return &log.Intents[i], nil
	}
	return nil, nil
}

// intentByID is the unfinished answer id, nil if none.
func (l *Local) intentByID(id string) (*store.AnswerIntent, error) {
	return l.findIntent(func(in store.AnswerIntent) bool { return in.ID == id })
}

// updateAnswers runs fn on the answers' log, even when ctx is cancelled,
// within answersLogTimeout (recordContext). Only during Serve, which a logout
// stops before it wipes the log: an answer still running then never writes it
// again.
func (l *Local) updateAnswers(ctx context.Context, fn func(*store.AnswerLog) error) error {
	ctx, done := recordContext(ctx)
	defer done()
	return l.onWriter(func(*cache.Cache, *served) error {
		if err := l.answers.Update(ctx, fn); err != nil {
			return storeError(err, l.keyFile())
		}
		return nil
	})
}

// errIntentGone: the intent a step belongs to was removed meanwhile.
var errIntentGone = errors.New("the answer is no longer in progress")

// advanceAnswer applies fn to in, here and in the log, with the activity
// entry when there is one. The log is left as it was on an error. in's
// alarms are the log's: a save of newer ones empties them there meanwhile
// (alarmsReplaced).
func (l *Local) advanceAnswer(ctx context.Context, in *store.AnswerIntent, entry *store.ActivityEntry, fn func(*store.AnswerIntent)) error {
	applied := false
	err := l.updateAnswers(ctx, func(log *store.AnswerLog) error {
		i := slices.IndexFunc(log.Intents, func(x store.AnswerIntent) bool { return x.ID == in.ID })
		if i < 0 {
			return errIntentGone
		}
		in.Alarms = log.Intents[i].Alarms
		fn(in)
		applied = true
		log.Intents[i] = *in
		if entry != nil {
			log.Activity = append(log.Activity, *entry)
		}
		return nil
	})
	if !applied {
		fn(in)
	}
	return err
}

// removeIntent ends in, with the activity entry when there is one, and wakes
// the answers waiting for it. It runs even when ctx is cancelled, and
// outside Serve too (dropAnswers): an intent a logout wiped is not there any
// more, and then nothing is written. answerMu is held.
func (l *Local) removeIntent(ctx context.Context, in store.AnswerIntent, entry *store.ActivityEntry) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	err := l.answers.Update(ctx, func(log *store.AnswerLog) error {
		n := len(log.Intents)
		log.Intents = slices.DeleteFunc(log.Intents, func(x store.AnswerIntent) bool { return x.ID == in.ID })
		if entry != nil && len(log.Intents) < n {
			log.Activity = append(log.Activity, *entry)
		}
		return nil
	})
	if err != nil {
		return storeError(err, l.keyFile())
	}
	delete(l.answerDone, in.ID)
	close(l.answerSettled)
	l.answerSettled = make(chan struct{})
	return nil
}

// answerRecorded ends in, which Proton holds entirely, with the activity
// entry when there is one. If the log cannot be written, answerDone
// remembers it: only its removal is left, and an answer given elsewhere
// since is not written over.
func (l *Local) answerRecorded(ctx context.Context, in store.AnswerIntent, entry *store.ActivityEntry) error {
	l.answerDone[in.ID] = entry
	return l.removeIntent(ctx, in, entry)
}

// alarmsReplaced takes the alarms of the rows writes was just written to out
// of the answers to uid that wait, then out of the unfinished one, if there
// is one: the last ones saved stay. With by, writes are by's, an answer's
// that waited: only the answers that waited before it are older. The
// calendar's lock is held, as it is while an answer's alarms are written
// (recordAnswer).
func (l *Local) alarmsReplaced(ctx context.Context, calID, uid string, writes []PersonalWrite, by *waitingAlarms) {
	stale := func(a store.IntentAlarm) bool {
		return slices.ContainsFunc(writes, func(p PersonalWrite) bool { return p.EventID == a.EventID })
	}
	waited := false
	l.alarmsMu.Lock()
	for h := range l.alarmsWaiting {
		if h.calID == calID && h.uid == uid && (by == nil || h.order < by.order) {
			n := len(h.writes)
			h.writes = slices.DeleteFunc(h.writes, func(p PersonalWrite) bool { return stale(store.IntentAlarm{EventID: p.EventID}) })
			waited = waited || len(h.writes) < n
		}
	}
	l.alarmsMu.Unlock()
	in, err := l.intentOf(calID, uid)
	// waited: answerAgain may be writing them into the log right now, which
	// the read just made would not show.
	if err == nil && (waited || in != nil && slices.ContainsFunc(in.Alarms, stale)) {
		err = l.updateAnswers(ctx, func(log *store.AnswerLog) error {
			for i, x := range log.Intents {
				if x.CalendarID == calID && x.UID == uid {
					log.Intents[i].Alarms = slices.DeleteFunc(x.Alarms, stale)
				}
			}
			return nil
		})
	}
	if err != nil {
		l.serveLog().Warn("an unfinished answer may write older alarms over the ones just saved", "calendar", calID)
	}
}

func (l *Local) activity(in store.AnswerIntent, kind store.ActivityKind, detail string) *store.ActivityEntry {
	return &store.ActivityEntry{At: l.o.Now(), Kind: kind, Title: cut(in.Title, maxKept), Counterparty: cut(in.To, maxKept), Detail: detail, Answer: in.Answer, Emailed: !in.NoReply,
		Held: heldOf(in)}
}

// pendingEntry is the activity entry of in, left unfinished by cause.
func (l *Local) pendingEntry(in store.AnswerIntent, kind store.ActivityKind, cause error) *store.ActivityEntry {
	return l.activity(in, kind, answerCause(cause))
}

// heldOf is whether Proton holds in's status: in.Previous is the answer's
// once the rows read from Proton showed it, or once Proton acknowledged it
// (Unseen: nothing was read since, so pcb cannot tell).
func heldOf(in store.AnswerIntent) store.StatusHeld {
	switch {
	case in.Previous != mail.Answer(in.Answer).Status():
		return store.HeldNo
	case in.Unseen:
		return store.HeldUnknown
	}
	return store.HeldYes
}

// answerCall runs op on the session of account (Serve's), and returns op's
// own error when it failed, for api.MayHaveApplied and answerCause to read.
func (l *Local) answerCall(ctx context.Context, account string, op func(context.Context, *api.Client) error) error {
	var opErr error
	err := l.withSession(ctx, func(ctx context.Context, c *api.Client, acc store.Account) error {
		if acc.ID != account {
			return otherAccount()
		}
		opErr = op(ctx, c)
		return opErr
	})
	if err != nil && opErr != nil {
		err = opErr
	}
	l.noteVerification(err)
	return err
}

// errNotTried is the cause of a send or a read back that was never called:
// no session, or no keys. It may be called later.
var errNotTried = errors.New("not called")

// mailCall is answerCall for a send or its read back, which never runs
// twice: the result says how it went; when it did not run it is res, its
// Cause errNotTried and why.
func (l *Local) mailCall(ctx context.Context, account string, res mail.Result, op func(context.Context, *api.Client) mail.Result) mail.Result {
	err := l.answerCall(ctx, account, func(ctx context.Context, c *api.Client) error {
		res = op(ctx, c)
		return nil
	})
	if err != nil {
		res.Cause = fmt.Errorf("%w: %w", errNotTried, err)
		return res
	}
	l.noteVerification(res.Cause)
	return res
}

// noteVerification raises the alert of a write when err is Proton asking for
// a human verification (ruling M4-R44).
func (l *Local) noteVerification(err error) {
	if humanVerificationAsked(err) {
		l.noteHuman(hvWrite)
		l.serveLog().Warn("Proton asks for a human verification: a person must complete it in the Proton web app before pcb can go on with an invitation")
	}
}

// recipient reads how an email to the address to is sealed, on the session of
// Serve's account.
func (l *Local) recipient(ctx context.Context, to string) (rcp mail.Recipient, err error) {
	var account string
	if err := l.onWriter(func(_ *cache.Cache, s *served) error { account = s.account; return nil }); err != nil {
		return rcp, err
	}
	err = l.answerCall(ctx, account, func(ctx context.Context, c *api.Client) error {
		var err error
		rcp, err = mail.LookupRecipient(ctx, c, to)
		return err
	})
	return rcp, err
}

// upgradeInvitation makes master, an auto-added row, one wrapped to the
// calendar key, the step Proton's apps take before a first answer, and moves
// its pin to the packets pcb just sent (RepinRow): the change is pcb's own.
// The key that opens the row's packet is its AddressID's, the invited
// address; from's when the row names none.
func (l *Local) upgradeInvitation(ctx context.Context, w *write, master cache.StoredRow, from string) error {
	was := cache.PinOf(master.Raw)
	var f struct{ AddressID string }
	_ = json.Unmarshal(master.Raw, &f) // the row opened: at worst no AddressID
	var packet string
	err := l.withKeys(w, func(a *calendar.Access, k GroupKeys) error {
		kr := k.Addresses[f.AddressID]
		if kr == nil {
			kr = k.Own(from)
		}
		var err error
		packet, err = cards.Rewrap(was.Address, kr, a.Primary)
		return err
	})
	if err != nil {
		return err
	}
	err = l.answerCall(ctx, w.account, func(ctx context.Context, c *api.Client) error {
		return events.Upgrade(ctx, c, w.calID, master.ID, packet)
	})
	if err != nil {
		return err
	}
	err = l.onWriter(func(db *cache.Cache, _ *served) error {
		return l.cacheFail(db.RepinRow(context.WithoutCancel(ctx), w.calID, master.ID, was, cache.Pin{Shared: packet, Calendar: was.Calendar}))
	})
	if err != nil {
		// The row reads as changed from then on, which an invitation's
		// writes allow (preparePut).
		w.log.Warn("an upgraded invitation could not be pinned again", "calendar", w.calID)
	}
	return nil
}

// sender is the account's address email and its unlocked keyring.
func (ks *keyState) sender(email string) (gpa.Address, *crypto.KeyRing, bool) {
	kr := ks.own[strings.ToLower(email)]
	i := slices.IndexFunc(ks.u.Addresses, func(a gpa.Address) bool { return strings.EqualFold(a.Email, email) })
	if kr == nil || i < 0 {
		return gpa.Address{}, nil, false
	}
	return ks.u.Addresses[i], kr, true
}

// answerJournal records a send's steps in its intent (mail.Journal).
type answerJournal struct {
	l  *Local
	in *store.AnswerIntent
}

func (j answerJournal) Drafted(ctx context.Context, draftID string) error {
	return j.l.advanceAnswer(ctx, j.in, nil, func(n *store.AnswerIntent) { n.Step, n.DraftID = store.StepDrafted, draftID })
}

func (j answerJournal) Sending(ctx context.Context) error {
	return j.l.advanceAnswer(ctx, j.in, nil, func(n *store.AnswerIntent) { n.Step, n.SendAt = store.StepSending, j.l.o.Now() })
}

// sendReply sends the REPLY of in about event, the stored master, to rcp,
// and counts it in the rate. It runs at most once from StepSending on
// (mail.Send). When ctx's time ran out during the send, the read back that
// Send makes on it cannot run: it is made here, within readBackTimeout. A
// ctx that was cancelled (Serve ends) gets none: the next start reads it.
// Every email of an answer leaves from here: on the route in holds, after
// aliasReply's checks. answerMu is held.
func (l *Local) sendReply(ctx context.Context, account string, in *store.AnswerIntent, event ical.Component, rcp mail.Recipient) mail.Result {
	_, ks := l.r.acquire()
	defer l.r.release(ks)
	if ks == nil || ks.account != account {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: fmt.Errorf("%w: %w", errNotTried, errKeysDropped())}
	}
	from, kr, ok := ks.sender(in.Sender())
	if !ok {
		return l.neverSent(ctx, account, *in, errors.New("the address to send from has no unlocked key"))
	}
	msg, err := mail.BuildReply(mail.Reply{From: in.From, To: in.To, ProtonOrganizer: rcp.Internal && !in.Aliased(),
		Answer: mail.Answer(in.Answer), Comment: in.Comment, Event: event, Now: l.o.Now()})
	if err == nil {
		err = l.aliasReply(*in, msg, &from, ks.u.Addresses)
	}
	if err != nil {
		return l.neverSent(ctx, account, *in, err)
	}
	res := l.mailCall(ctx, account, mail.Result{Outcome: mail.OutcomeNotSent}, func(ctx context.Context, c *api.Client) mail.Result {
		l.answerRate.add(l.o.Now())
		return mail.Send(ctx, c, from, kr, []mail.Addressee{{Email: in.Recipient(), Recipient: rcp}}, msg, in.DraftID, answerJournal{l, in}, l.o.Now)
	})
	if res.Outcome == mail.OutcomeUnknown && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return l.resolveReply(context.WithoutCancel(ctx), account, *in)
	}
	return res
}

// resolveReply reads back the draft of in, whose send was called, within
// readBackTimeout (mail.Resolve).
func (l *Local) resolveReply(ctx context.Context, account string, in store.AnswerIntent) mail.Result {
	return l.resolveDraft(ctx, account, in.DraftID, in.SendAt)
}

// resolveDraft is resolveReply for the draft draftID of any email, whose send
// was called at sendAt.
func (l *Local) resolveDraft(ctx context.Context, account, draftID string, sendAt time.Time) mail.Result {
	ctx, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	return l.mailCall(ctx, account, mail.Result{Outcome: mail.OutcomeUnknown, DraftID: draftID}, func(ctx context.Context, c *api.Client) mail.Result {
		return mail.Resolve(ctx, c, draftID, sendAt, l.o.Now())
	})
}

// discardDraft deletes the draft of in, which was never sent (StepDrafted),
// and says what it found: mail.Resolve with no grace to wait for.
func (l *Local) discardDraft(ctx context.Context, account string, in store.AnswerIntent) mail.Result {
	return l.resolveDraft(ctx, account, in.DraftID, time.Time{})
}

// neverSent is the result of a reply pcb gives up before any send of it
// (in is not at StepSending), for cause: its draft, if there is one, is
// deleted.
func (l *Local) neverSent(ctx context.Context, account string, in store.AnswerIntent, cause error) mail.Result {
	return l.giveUpDraft(ctx, account, in.DraftID, cause)
}

// giveUpDraft is neverSent for the draft draftID ("": none) of any email. It
// runs even when ctx has ended.
func (l *Local) giveUpDraft(ctx context.Context, account, draftID string, cause error) mail.Result {
	res := mail.Result{Outcome: mail.OutcomeNotSent, DraftID: draftID, Cause: cause}
	if draftID == "" {
		return res
	}
	draft := l.resolveDraft(context.WithoutCancel(ctx), account, draftID, time.Time{})
	if draft.Outcome == mail.OutcomeSent {
		return draft
	}
	res.DraftLeft = draft.Outcome != mail.OutcomeNotSent
	return res
}

// refusedForGood reports whether err is Proton's refusal of one call, which
// the same call would get again: not a call that may have applied, nor one
// that the session, the network, a rate or a human verification stopped.
func refusedForGood(ctx context.Context, err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && !api.MayHaveApplied(err) && !api.SessionWide(ctx, err) && !humanVerificationAsked(err)
}

// rowStatus is an attendee's status on one row.
type rowStatus struct {
	eventID, attendeeID string
	status              int
	// token is the attendee's on an alias's event, whose rows are written
	// whole (statusHeld): whether Proton then keeps the ID is not known.
	token string
}

// recorded is what recordAnswer did when it did not fail.
type recorded struct {
	drop    string // why the answer no longer holds, nothing written; "" when Proton holds it
	refused error  // Proton's refusal of the alarms, which are then given up
}

// errNotReadBack: Proton acknowledged every write of an answer, and the rows
// could not be read to check it.
var errNotReadBack = errors.New("the answer could not be read back")

// recordAnswer makes Proton hold in's answer: the status of the account's
// attendee on the master row, status 0 on each exception row, then in's
// alarms. It first reads the rows (standing) and writes only what they do
// not hold yet. It then reads the rows back into the cache, and does not
// fail only when they hold all of it, whatever Proton answered: every write
// may be repeated. Alarms that Proton refuses for good are left out.
//
// On an alias's event the statuses are one write of their rows
// (syncStatuses), and the event's record says last when it was answered
// (answeredAlias): a failure there is repaired by the next try, which finds
// the rows as they should be.
//
// What the rows read back hold is marked in in (Previous, Exceptions): the
// caller records in on a failure, and an answer given elsewhere from then on
// is not written over, even one that says what the row said before. A write
// Proton acknowledged and those rows do not show is to be made again; when
// they could not be read, the acknowledgement is all there is, and counts as
// done. An exception row that is gone, or was answered
// elsewhere since, is left alone. The caller bounds ctx (readBackTimeout).
func (l *Local) recordAnswer(ctx context.Context, in *store.AnswerIntent) (recorded, error) {
	w, err := l.beginWrite(ctx, in.CalendarID)
	if err != nil {
		drop, err := calendarGone(err)
		return recorded{drop: drop}, err
	}
	defer w.unlock()
	s, err := l.standing(ctx, w, in)
	if err != nil || s.drop != "" {
		return recorded{drop: s.drop}, err
	}
	// Read under the calendar's lock: no save of newer alarms comes between
	// (alarmsReplaced).
	kept, err := l.intentByID(in.ID)
	if err != nil {
		return recorded{}, err
	}
	if kept == nil {
		return recorded{}, errIntentGone
	}
	in.Alarms = kept.Alarms
	alarms, err := alarmsToWrite(*in, s.group)
	if err != nil {
		return recorded{}, err
	}
	answer := mail.Answer(in.Answer).Status()
	status := func(eventID, attendeeID string, status int) rowStatus {
		x := rowStatus{eventID: eventID, attendeeID: attendeeID, status: status}
		if in.Aliased() {
			x.token = tokenOf(rowOf(s.group, eventID), attendeeID)
		}
		return x
	}
	want := []rowStatus{status(in.EventID, s.now.AttendeeID, answer)}
	var writes []rowStatus
	if s.now.Previous != answer {
		writes = append(writes, want[0])
	}
	var resets []store.IntentAttendee
	for _, x := range s.now.Exceptions {
		i := slices.IndexFunc(in.Exceptions, func(y store.IntentAttendee) bool { return y.EventID == x.EventID })
		if i >= 0 && x.Previous != events.StatusNeedsAction && x.Previous == in.Exceptions[i].Previous {
			reset := status(x.EventID, x.AttendeeID, events.StatusNeedsAction)
			want, writes, resets = append(want, reset), append(writes, reset), append(resets, in.Exceptions[i])
		}
	}
	in.Exceptions = resets
	if len(writes) == 0 && len(alarms) == 0 {
		return recorded{}, l.answeredAlias(ctx, *in)
	}

	var acked []rowStatus
	done := func(x rowStatus) {
		if x.eventID == in.EventID {
			in.Previous = answer
		}
		in.Exceptions = slices.DeleteFunc(in.Exceptions, func(y store.IntentAttendee) bool { return y.EventID == x.eventID })
	}
	var failed error
	if in.Aliased() {
		acked, failed = l.syncStatuses(ctx, w, in.UID, s.group, writes)
	} else {
		acked, failed = l.putStatuses(ctx, w, writes)
	}
	var out recorded
	var wantAlarms []PersonalWrite
	for _, p := range alarms { // one at a time: a refused row does not keep the next from its own
		if failed == nil {
			_, sendErr, err := l.sendPersonal(ctx, w, []PersonalWrite{p})
			if err == nil && refusedForGood(ctx, sendErr) {
				out.refused = cmp.Or(out.refused, sendErr)
				continue
			}
			failed = errors.Join(sendErr, err)
		}
		wantAlarms = append(wantAlarms, p)
	}
	rows, err := l.listRows(ctx, w, in.UID)
	if err != nil {
		for _, x := range acked {
			done(x)
			in.Unseen = in.Unseen || x.eventID == in.EventID // acknowledged, not seen
		}
		if failed == nil {
			failed = errNotReadBack
		}
		return recorded{}, errors.Join(failed, err)
	}
	stored := l.fault("store")
	if stored == nil {
		stored = l.storeRows(ctx, w, in.UID, rows)
	}
	held := true
	for _, x := range want {
		if statusHeld(x, rows) {
			done(x)
			if x.eventID == in.EventID {
				in.Unseen = false
			}
		} else {
			held = false
		}
	}
	if !held || !personalHeld(wantAlarms, rows) {
		return recorded{}, errors.Join(failed, notConfirmed())
	}
	if err := l.answeredAlias(ctx, *in); err != nil {
		return recorded{}, err
	}
	l.clearHuman(hvWrite)
	if stored != nil {
		w.log.Warn("an answer was recorded but the cache could not store it; the next sync pass will", "calendar", w.calID)
	}
	if out.refused != nil {
		w.log.Warn("Proton refused an answer's reminders: they are not set", "calendar", w.calID, "cause", answerCause(out.refused))
	}
	return out, nil
}

// putStatuses writes the statuses writes one by one, and returns those Proton
// acknowledged.
func (l *Local) putStatuses(ctx context.Context, w *write, writes []rowStatus) (acked []rowStatus, err error) {
	now := l.o.Now().Unix()
	err = l.answerCall(ctx, w.account, func(ctx context.Context, c *api.Client) error {
		for _, x := range writes {
			if err := events.PutAttendeeStatus(ctx, c, w.calID, x.eventID, x.attendeeID, x.status, now); err != nil {
				return err
			}
			acked = append(acked, x)
		}
		return nil
	})
	return acked, err
}

// recordedEntry is the status-recorded entry of in; refused, when not nil,
// is Proton's refusal of its alarms.
func (l *Local) recordedEntry(in store.AnswerIntent, refused error) *store.ActivityEntry {
	detail := ""
	if refused != nil {
		detail = "Proton refused the reminders: " + answerCause(refused)
	}
	return l.activity(in, store.ActivityStatusRecorded, detail)
}

// statusHeld reports whether rows, read back, hold x.
func statusHeld(x rowStatus, rows []events.Row) bool {
	i := slices.IndexFunc(rows, func(r events.Row) bool { return r.ID == x.eventID })
	if i < 0 {
		return false
	}
	var f struct{ Attendees []rowAttendee }
	return json.Unmarshal(rows[i].Raw, &f) == nil &&
		slices.ContainsFunc(f.Attendees, func(a rowAttendee) bool {
			return (a.ID == x.attendeeID || x.token != "" && a.Token == x.token) && a.Status == x.status
		})
}

// alarmsToWrite is in's alarms as writes, with the colours g holds, for the
// rows of g that do not hold them yet. A row that is gone gets none.
func alarmsToWrite(in store.AnswerIntent, g cache.Group) ([]PersonalWrite, error) {
	var out []PersonalWrite
	for _, a := range in.Alarms {
		row := rowOf(g, a.EventID)
		if row.ID == "" {
			continue
		}
		p := PersonalWrite{EventID: a.EventID, Defaults: string(bytes.TrimSpace(a.Notifications)) == "null"}
		if !p.Defaults && json.Unmarshal(a.Notifications, &p.Notifications) != nil {
			return nil, errors.New("an unfinished answer's alarms cannot be read")
		}
		if !personalHeld([]PersonalWrite{p}, []events.Row{{ID: row.ID, Raw: row.Raw}}) {
			out = append(out, p)
		}
	}
	return recoloured(out, g), nil
}

// Why an unfinished answer is dropped, as the activity says it.
const (
	dropSwitchOff = "answering invitations was turned off"
	dropEnded     = "the event has ended"
	dropGone      = "the invitation is gone"
	dropUninvited = "the account is no longer invited"
	dropChanged   = "the organizer changed the event"
	dropElsewhere = "the invitation was answered elsewhere"
	// dropOtherShown is dropElsewhere's words when Proton only acknowledged
	// pcb's status (dropEntry).
	dropOtherShown = "the invitation shows another answer"
	dropKeyless    = "pcb cannot send from the invited address: its key is not unlocked"
)

// calendarGone is dropGone for a calendar Proton no longer lists, else err:
// any other failure says nothing about the event.
func calendarGone(err error) (string, error) {
	if errors.Is(err, ErrNoSuchCalendar) {
		return dropGone, nil
	}
	return "", err
}

// standing is an unfinished answer set against the rows Proton holds now.
type standing struct {
	now     AnswerWrite // the answer built again; Previous is the row's status now
	group   cache.Group
	keyless bool   // the address to send from has no unlocked key
	drop    string // why the answer no longer holds, "" when it does
}

// standing reads in's rows again from Proton and says whether its answer
// still holds. It does not when the row is gone, the account is not invited
// on it any more, the organizer raised its SEQUENCE, or the row's status is
// neither the one before the answer nor the answer: another one was given
// elsewhere. Nor does it, at any step, when an alias's event moved without a
// higher SEQUENCE: its status would be shown on a time the person never saw,
// where a direct invitation's is Proton's to judge. A read that fails, like
// rows that cannot be read, is an error and never a reason to drop. A row that shows the answer is marked in in
// (Previous): from then on the one before it is an answer given elsewhere
// too. The calendar's lock is held.
func (l *Local) standing(ctx context.Context, w *write, in *store.AnswerIntent) (standing, error) {
	g, live, err := l.refreshRows(ctx, w, in.UID)
	if err != nil {
		return standing{}, err
	}
	s := standing{group: g}
	if !live || rowOf(g, in.EventID).ID == "" {
		s.drop = dropGone
		return s, nil
	}
	own := l.ownAddresses() // before withKeys: it takes the keys' lock itself
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		s.keyless = k.Own(in.Sender()) == nil
		var err error
		s.now, err = answerWriteFor(OpenGroup(g, k), mail.Answer(in.Answer), in.From, func(email string) bool {
			return own(email) || strings.EqualFold(email, in.From)
		})
		var r *WriteRefusal
		switch {
		case !errors.As(err, &r):
			return err
		case r.Code == RefuseInvitation, r.Code == RefuseInvitationOccurrence, r.Reason == reasonNotInvited:
			s.drop = dropUninvited
			return nil
		}
		return w.planError(err)
	})
	if err != nil || s.drop != "" {
		return s, err
	}
	switch {
	case s.now.MasterID != in.EventID:
		s.drop = dropGone
	case s.now.Sequence > in.Sequence, in.Aliased() && in.Meeting != "" && in.Meeting != ical.SharedSignedDigest(s.now.Event):
		s.drop = dropChanged
	case s.now.Previous == s.now.Answer.Status():
		in.Previous, in.Unseen = s.now.Previous, false
	case s.now.Previous != in.Previous:
		s.drop = dropElsewhere
	}
	if in.Aliased() {
		l.numberReply(in.UID, &s.now)
	}
	return s, nil
}

// answersSwitch is the account's answers switch, or an error when state.json
// does not tell (switches reads that as off).
func (l *Local) answersSwitch() (bool, error) {
	st, err := store.LoadState(l.o.Dirs.State)
	if err != nil {
		return false, stateError(err)
	}
	return st.Answers, nil
}

// replyNotSent ends in, whose email did not leave and will not:
// RefuseReplyNotSent. If the log cannot be written, the intent may still be
// resumed, and its email sent, later: the outcome is then unknown.
func (l *Local) replyNotSent(ctx context.Context, in *store.AnswerIntent, res mail.Result) error {
	if err := l.endNotSent(ctx, *in, res); err != nil {
		l.serveLog().Warn("an answer that was not sent could not be dropped", "calendar", in.CalendarID)
		return outcomeUnknown()
	}
	hint := "answer again; pcb's log says why it was not sent"
	final := errors.Is(res.Cause, errLeaksAccount)
	if final {
		hint = "do not answer again: " + answerCause(res.Cause)
	}
	return answerFailed(&WriteRefusal{Code: RefuseReplyNotSent, Status: http.StatusBadGateway, Final: final,
		Reason: "the reply to the organizer could not be sent, so the answer was not recorded"}, hint)
}

// endNotSent ends in with a reply-not-sent entry that says why, from res.
func (l *Local) endNotSent(ctx context.Context, in store.AnswerIntent, res mail.Result) error {
	detail := answerCause(res.Cause)
	if res.DraftLeft {
		detail += "; its draft is still in Proton Mail"
	}
	l.serveLog().Warn("an answer's reply was not sent: nothing was recorded", "calendar", in.CalendarID, "step", in.Step, "cause", detail, "error", unclassified(res.Cause), "draft_left", res.DraftLeft, "delete_cause", deleteCause(res.DeleteErr, answerCause))
	return l.removeIntent(ctx, in, l.activity(in, store.ActivityReplyNotSent, detail))
}

// replyUnknown keeps in, whose email may have left: RefuseReplyOutcomeUnknown.
func (l *Local) replyUnknown(ctx context.Context, in *store.AnswerIntent, res mail.Result) error {
	detail := answerCause(res.Cause)
	l.serveLog().Warn("an answer's reply may have been sent: nothing more is written until pcb knows", "calendar", in.CalendarID, "cause", detail, "error", unclassified(res.Cause))
	l.postponeAnswer(ctx, in, l.activity(*in, store.ActivityReplyOutcomeUnknown, detail))
	return outcomeUnknown()
}

// answerPending keeps in, whose email left but whose status is not recorded.
func (l *Local) answerPending(ctx context.Context, in *store.AnswerIntent, cause error) {
	l.serveLog().Warn("an answer could not be recorded yet", "calendar", in.CalendarID, "cause", answerCause(cause), "error", unclassified(cause))
	l.postponeAnswer(ctx, in, l.pendingEntry(*in, store.ActivityStatusPending, cause))
}

// postponeAnswer sets in's next try, with an activity entry.
func (l *Local) postponeAnswer(ctx context.Context, in *store.AnswerIntent, entry *store.ActivityEntry) {
	err := l.advanceAnswer(ctx, in, entry, func(n *store.AnswerIntent) {
		n.NextTry = l.o.Now().Add(answerBackoff(n.Attempts))
	})
	if err != nil {
		l.serveLog().Warn("an unfinished answer's next try could not be recorded", "calendar", in.CalendarID)
	}
}

// answerCause says in a few fixed words why a step of an answer failed:
// Proton's status and code, never its text, which may quote an address. A
// cause it cannot tell is said so, never given a reason it may not have.
func answerCause(err error) string {
	text, _ := describeCause(err, "the reply")
	return text
}

// inviteCause is answerCause for an email to guests.
func inviteCause(err error) string {
	for _, own := range []error{errInterrupted, errMeetingOver, errMeetingGone} {
		if errors.Is(err, own) {
			return own.Error()
		}
	}
	if errors.Is(err, mail.ErrUnreachable) {
		return skippedDetail
	}
	text, _ := describeCause(err, "the email")
	return text
}

// deleteCause is cause (answerCause, inviteCause) of a failed delete of a
// draft, "" when it did not fail.
func deleteCause(err error, cause func(error) string) string {
	if err == nil {
		return ""
	}
	return cause(err)
}

// unclassified is err's own text when answerCause has no words for it (an
// error of pcb's own, which names no address), else "": for the log, which
// says more than the activity does.
func unclassified(err error) string {
	if _, ok := describeCause(err, ""); ok || err == nil {
		return ""
	}
	return err.Error()
}

// describeCause is answerCause, email being what the draft is of; named says
// whether a cause was recognised.
func describeCause(err error, email string) (text string, named bool) {
	var (
		ae    *api.Error
		entry *events.EntryError
		ne    net.Error
		ue    *url.Error
	)
	switch {
	case errors.Is(err, errLeaksAccount):
		return "the reply would have shown one of your own addresses to the organizer", true
	case errors.Is(err, errDirectReply):
		return "the event came through an alias, and the reply was not going back through it", true
	// What the read back of a draft found decides before the send's own
	// failure, which it joins.
	case errors.Is(err, mail.ErrDraftGone):
		return email + "'s draft is gone from Proton Mail", true
	case errors.Is(err, mail.ErrUnsentAfterGrace):
		return fmt.Sprintf("%s's draft still read unsent %d minutes after the send", email, int(mail.SendGrace.Minutes())), true
	case errors.Is(err, mail.ErrUnsentYet):
		return email + "'s draft still reads unsent: the send may yet complete", true
	case errors.Is(err, mail.ErrDraftUnread):
		return email + "'s draft could not be read", true
	case errors.Is(err, errNotReadBack):
		return "Proton could not be read back to check it", true
	case errors.As(err, &entry):
		return fmt.Sprintf("Proton refused the change, code %d", entry.Code), true
	case errors.As(err, &ae):
		return fmt.Sprintf("Proton answered HTTP %d, code %d", ae.Status, ae.Code), true
	case errors.Is(err, api.ErrSessionEnded):
		return "the Proton session ended", true
	case errors.Is(err, errNotTried):
		return "pcb had no usable Proton session or keys", true
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne), errors.As(err, &ue),
		errors.Is(err, events.ErrAmbiguous), errors.Is(err, mail.ErrAmbiguous), errorClass(err) == classNetwork:
		return "Proton gave no usable answer", true
	case errors.Is(err, ErrWriteNotConfirmed):
		return "Proton does not show it yet", true
	case errors.Is(err, api.ErrNotSent):
		return "the request could not be made", true
	}
	return "pcb could not complete it: see its log", false
}

// answerFailed is a failed answer. It is Blocked, not a Usage refusal: the
// answer itself was fine.
func answerFailed(r *WriteRefusal, hint string) error {
	return writeFail(exitcode.Blocked, r, hint)
}

func outcomeUnknown() error {
	return answerFailed(&WriteRefusal{Code: RefuseReplyOutcomeUnknown, Status: http.StatusGatewayTimeout,
		Reason: "pcb cannot tell yet whether the reply to the organizer was sent; it keeps checking"},
		"do not answer again yet: Proton Mail's Sent folder shows whether the reply left")
}

func tooManyAnswers(wait time.Duration) error {
	return answerFailed(&WriteRefusal{Code: RefuseTooManyAnswers, Status: http.StatusTooManyRequests, RetryAfter: wait,
		Reason: "too many answers within the hour"}, "retry in "+wait.Round(time.Second).String())
}

// answerInFlight refuses an answer while another is unfinished: in, or (nil)
// one to another event that is still running. It names in's next try, at
// least the first wait of the backoff.
func (l *Local) answerInFlight(in *store.AnswerIntent) error {
	wait := answerBackoff(0)
	if in != nil {
		wait = max(wait, in.NextTry.Sub(l.o.Now()))
	}
	return answerFailed(&WriteRefusal{Code: RefuseAnswerInFlight, Status: http.StatusServiceUnavailable, RetryAfter: wait,
		Reason: "an earlier answer is not finished yet"}, "retry in "+wait.Round(time.Second).String())
}
