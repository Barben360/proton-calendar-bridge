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
// recorded already). Recorded is false when the status write is left to the
// background, or the event changed before it (the activity says so).
type AnswerOutcome struct {
	Reply    string
	Recorded bool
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
	w.unlock()
	a := *p.Answer
	a.Seen = true // p was planned on the version the client's PUT holds
	_, err := l.answer(ctx, w.calID, uid, a, p.Personal, "")
	return err
}

// answer gives a to the invitation uid of calendar calID, with the alarm
// changes personal and, in the email, comment. In order:
//
//  1. its turn (answerTurn): the account's one answer in progress. An equal
//     answer still unfinished sends nothing more (answerAgain); a different
//     one is waited for. The answers switch is then read again: turned off
//     meanwhile, nothing is sent (ErrPreconditionFailed);
//  2. unless NoReply, how to seal the organizer's email, read before the
//     calendar's lock is taken: a slow answer holds up no sync nor write;
//  3. the rows, read again from Proton (answerNow): an answer settled while
//     this one waited may have upgraded the row, or recorded this very answer
//     (a client that repeats its PUT), which then sends nothing;
//  4. the rate (RefuseTooManyAnswers), NoReply answers aside;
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
// (dropAnswer), its status not written.
func (l *Local) answer(ctx context.Context, calID, uid string, a AnswerWrite, personal []PersonalWrite, comment string) (AnswerOutcome, error) {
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
		return l.answerAgain(ctx, *pending, personal, unlock != nil)
	}

	var rcp mail.Recipient
	var lookupErr error // told once the answer is known to need its email
	if !a.NoReply {
		rcp, lookupErr = l.recipient(pre, a.Organizer)
	}
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}
	defer w.unlock()
	organizer := a.Organizer
	a, group, err := l.answerNow(pre, w, uid, a)
	if err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}
	if !strings.EqualFold(a.Organizer, organizer) {
		return AnswerOutcome{}, preconditionFailed() // rcp is another person's
	}
	if a.Previous == a.Answer.Status() {
		if len(personal) > 0 {
			err = l.executePersonal(ctx, w, uid, recoloured(personal, group))
		}
		return AnswerOutcome{Reply: replyNone, Recorded: err == nil}, err
	}
	if !a.NoReply {
		if wait := l.answerRate.wait(l.o.Now()); wait > 0 {
			return AnswerOutcome{}, tooManyAnswers(wait)
		}
	}
	if err := l.sendable(pre); err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}

	run, cancelRun := context.WithTimeout(context.WithoutCancel(ctx), cmp.Or(l.answerSend, sendBudget))
	defer cancelRun()
	in := newIntent(calID, uid, a, personal, comment, l.o.Now())
	in.ProtonOrganizer = rcp.Internal
	if err := l.updateAnswers(ctx, func(log *store.AnswerLog) error { log.Intents = append(log.Intents, in); return nil }); err != nil {
		return AnswerOutcome{}, err
	}
	defer l.wakeAnswers() // however it ends, answerLoop looks at what it left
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
	switch drop, err := l.recordAnswer(rec, &in); {
	case err != nil:
		l.answerPending(ctx, &in, err)
	case drop != "":
		if err := l.dropAnswer(ctx, in, drop); err != nil {
			l.serveLog().Warn("an answer that no longer holds could not be dropped", "calendar", calID)
		}
	default:
		out.Recorded = true
		if err := l.answerRecorded(ctx, in, nil); err != nil {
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
// another answer, pending itself or one to another event, was running. A
// different one still unfinished when pre ends is RefuseAnswerInFlight.
func (l *Local) answerTurn(ctx, pre context.Context, calID, uid string, a AnswerWrite) (unlock func(), pending *store.AnswerIntent, err error) {
	for {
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
// same answer, from the same address, to the same version of the event. One
// recorded without an email does not stand for one that asks for it.
func equalAnswer(in store.AnswerIntent, a AnswerWrite) bool {
	return in.Answer == string(a.Answer) && strings.EqualFold(in.From, a.From) && in.Sequence == a.Sequence && (a.NoReply || !in.NoReply)
}

// answerAgain is an answer equal to the unfinished one in: no email. It
// succeeds once in's email left (or none was to), else its outcome is
// unknown. The alarms last sent are the ones to write: they replace in's
// when answerMu is held; when it is not, in is being recorded with its own,
// so other ones are RefuseAnswerInFlight.
func (l *Local) answerAgain(ctx context.Context, in store.AnswerIntent, personal []PersonalWrite, held bool) (AnswerOutcome, error) {
	if in.Step != store.StepSent {
		return AnswerOutcome{}, outcomeUnknown()
	}
	alarms := intentAlarms(personal)
	same := slices.EqualFunc(in.Alarms, alarms, func(x, y store.IntentAlarm) bool {
		return x.EventID == y.EventID && bytes.Equal(x.Notifications, y.Notifications)
	})
	switch {
	case same:
	case !held:
		return AnswerOutcome{}, l.answerInFlight(&in)
	default:
		if err := l.advanceAnswer(ctx, &in, nil, func(n *store.AnswerIntent) { n.Alarms = alarms }); err != nil {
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
	own := l.ownAddresses() // before withKeys: it takes the keys' lock itself
	var now AnswerWrite
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		var err error
		if now, err = answerWriteFor(OpenGroup(g, k), a.Answer, a.From, own); err != nil {
			return planError(err)
		}
		return nil
	})
	if err != nil {
		return AnswerWrite{}, cache.Group{}, err
	}
	if a.Seen && !a.sameMeeting(now) {
		return AnswerWrite{}, cache.Group{}, preconditionFailed()
	}
	now.NoReply = a.NoReply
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
		AttendeeID: a.AttendeeID, Upgrade: a.Upgrade, From: a.From, To: a.Organizer, Title: a.Title,
		Step: store.StepPrepared, Created: now, NextTry: now.Add(answerBackoff(0)), Ends: a.Ends, Alarms: intentAlarms(personal),
	}
	for _, x := range a.Exceptions {
		in.Exceptions = append(in.Exceptions, store.IntentAttendee(x))
	}
	return in
}

// intentAlarms is personal as an intent keeps it; a row's colour is read
// from the row when the alarms are written.
func intentAlarms(personal []PersonalWrite) []store.IntentAlarm {
	var out []store.IntentAlarm
	for _, p := range personal {
		raw, _ := json.Marshal(p.Notifications) // ints and strings: never fails
		out = append(out, store.IntentAlarm{EventID: p.EventID, Notifications: raw})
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
// within answersLogTimeout. Only during Serve, which a logout stops before
// it wipes the log: an answer still running then never writes it again.
func (l *Local) updateAnswers(ctx context.Context, fn func(*store.AnswerLog) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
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
// of the unfinished answer to uid, if there is one: the last ones saved
// stay. The calendar's lock is held, as it is while an answer's alarms are
// written (recordAnswer).
func (l *Local) alarmsReplaced(ctx context.Context, calID, uid string, writes []PersonalWrite) {
	stale := func(a store.IntentAlarm) bool {
		return slices.ContainsFunc(writes, func(p PersonalWrite) bool { return p.EventID == a.EventID })
	}
	in, err := l.intentOf(calID, uid)
	if err == nil && in != nil && slices.ContainsFunc(in.Alarms, stale) {
		err = l.updateAnswers(ctx, func(log *store.AnswerLog) error {
			for i := range log.Intents {
				if log.Intents[i].ID == in.ID {
					log.Intents[i].Alarms = slices.DeleteFunc(log.Intents[i].Alarms, stale)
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
	return &store.ActivityEntry{At: l.o.Now(), Kind: kind, Title: in.Title, Counterparty: in.To, Detail: detail}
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
		l.serveLog().Warn("Proton asks for a human verification: a person must complete it in the Proton web app before pcb can answer an invitation")
	}
}

// recipient reads how an email to the organizer is sealed, on the session of
// Serve's account.
func (l *Local) recipient(ctx context.Context, organizer string) (rcp mail.Recipient, err error) {
	var account string
	if err := l.onWriter(func(_ *cache.Cache, s *served) error { account = s.account; return nil }); err != nil {
		return rcp, err
	}
	err = l.answerCall(ctx, account, func(ctx context.Context, c *api.Client) error {
		var err error
		rcp, err = mail.LookupRecipient(ctx, c, organizer)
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
// answerMu is held.
func (l *Local) sendReply(ctx context.Context, account string, in *store.AnswerIntent, event ical.Component, rcp mail.Recipient) mail.Result {
	_, ks := l.r.acquire()
	defer l.r.release(ks)
	if ks == nil || ks.account != account {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: fmt.Errorf("%w: %w", errNotTried, errKeysDropped())}
	}
	from, kr, ok := ks.sender(in.From)
	if !ok {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: errors.New("the invited address has no unlocked key")}
	}
	msg, err := mail.BuildReply(mail.Reply{From: in.From, To: in.To, ProtonOrganizer: rcp.Internal,
		Answer: mail.Answer(in.Answer), Comment: in.Comment, Event: event, Now: l.o.Now()})
	if err != nil {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: err, DraftLeft: in.DraftID != ""}
	}
	res := l.mailCall(ctx, account, mail.Result{Outcome: mail.OutcomeNotSent}, func(ctx context.Context, c *api.Client) mail.Result {
		l.answerRate.add(l.o.Now())
		return mail.Send(ctx, c, from, kr, in.To, rcp, msg, in.DraftID, answerJournal{l, in}, l.o.Now)
	})
	if res.Outcome == mail.OutcomeUnknown && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return l.resolveReply(context.WithoutCancel(ctx), account, *in)
	}
	return res
}

// resolveReply reads back the draft of in, whose send was called, within
// readBackTimeout (mail.Resolve).
func (l *Local) resolveReply(ctx context.Context, account string, in store.AnswerIntent) mail.Result {
	ctx, cancel := context.WithTimeout(ctx, readBackTimeout)
	defer cancel()
	return l.mailCall(ctx, account, mail.Result{Outcome: mail.OutcomeUnknown, DraftID: in.DraftID}, func(ctx context.Context, c *api.Client) mail.Result {
		return mail.Resolve(ctx, c, in.DraftID, in.SendAt, l.o.Now())
	})
}

// rowStatus is an attendee's status on one row.
type rowStatus struct {
	eventID, attendeeID string
	status              int
}

// recordAnswer makes Proton hold in's answer: the status of the account's
// attendee on the master row, status 0 on each exception row, then in's
// alarms. It first reads the rows (standing) and writes only what they do
// not hold yet: drop says why the answer no longer holds, with nothing
// written. It then reads the rows back into the cache, and is nil only when
// they hold all of it, whatever Proton answered: every write may be
// repeated. What they do hold is marked in in, which the caller records: an
// answer given elsewhere from then on is not written over. An exception row
// that is gone, or was answered elsewhere since, is left alone. The caller
// bounds ctx (readBackTimeout).
func (l *Local) recordAnswer(ctx context.Context, in *store.AnswerIntent) (drop string, err error) {
	w, err := l.beginWrite(ctx, in.CalendarID)
	if err != nil {
		return calendarGone(err)
	}
	defer w.unlock()
	s, err := l.standing(ctx, w, *in)
	if err != nil || s.drop != "" {
		return s.drop, err
	}
	// Read under the calendar's lock: no save of newer alarms comes between
	// (alarmsReplaced).
	kept, err := l.intentByID(in.ID)
	if err != nil {
		return "", err
	}
	if kept == nil {
		return "", errIntentGone
	}
	in.Alarms = kept.Alarms
	personal, err := alarmsToWrite(*in, s.group)
	if err != nil {
		return "", err
	}
	answer := mail.Answer(in.Answer).Status()
	want := []rowStatus{{in.EventID, s.now.AttendeeID, answer}}
	var writes []rowStatus
	if s.now.Previous != answer {
		writes = append(writes, want[0])
	}
	for _, x := range s.now.Exceptions {
		i := slices.IndexFunc(in.Exceptions, func(y store.IntentAttendee) bool { return y.EventID == x.EventID })
		if i >= 0 && x.Previous != events.StatusNeedsAction && x.Previous == in.Exceptions[i].Previous {
			reset := rowStatus{x.EventID, x.AttendeeID, events.StatusNeedsAction}
			want, writes = append(want, reset), append(writes, reset)
		}
	}
	if len(writes) == 0 && len(personal) == 0 {
		return "", nil
	}

	now := l.o.Now().Unix()
	failed := l.answerCall(ctx, w.account, func(ctx context.Context, c *api.Client) error {
		for _, x := range writes {
			if err := events.PutAttendeeStatus(ctx, c, in.CalendarID, x.eventID, x.attendeeID, x.status, now); err != nil {
				return err
			}
		}
		return nil
	})
	if failed == nil && len(personal) > 0 {
		_, sendErr, err := l.sendPersonal(ctx, w, personal)
		failed = errors.Join(sendErr, err)
	}
	rows, err := l.listRows(ctx, w, in.UID)
	if err != nil {
		return "", errors.Join(failed, err)
	}
	stored := l.fault("store")
	if stored == nil {
		stored = l.storeRows(ctx, w, in.UID, rows)
	}
	missing := slices.DeleteFunc(want, func(x rowStatus) bool { return statusHeld(x, rows) })
	if !slices.ContainsFunc(missing, func(x rowStatus) bool { return x.eventID == in.EventID }) {
		in.Previous = answer
	}
	in.Exceptions = slices.DeleteFunc(slices.Clone(in.Exceptions), func(x store.IntentAttendee) bool {
		return !slices.ContainsFunc(missing, func(m rowStatus) bool { return m.eventID == x.EventID })
	})
	if len(missing) > 0 || !personalHeld(personal, rows) {
		return "", errors.Join(failed, notConfirmed())
	}
	l.clearHuman(hvWrite)
	if stored != nil {
		w.log.Warn("an answer was recorded but the cache could not store it; the next sync pass will", "calendar", w.calID)
	}
	return "", nil
}

// statusHeld reports whether rows, read back, hold x.
func statusHeld(x rowStatus, rows []events.Row) bool {
	i := slices.IndexFunc(rows, func(r events.Row) bool { return r.ID == x.eventID })
	if i < 0 {
		return false
	}
	var f struct{ Attendees []rowAttendee }
	return json.Unmarshal(rows[i].Raw, &f) == nil &&
		slices.ContainsFunc(f.Attendees, func(a rowAttendee) bool { return a.ID == x.attendeeID && a.Status == x.status })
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
		p := PersonalWrite{EventID: a.EventID}
		if err := json.Unmarshal(a.Notifications, &p.Notifications); err != nil {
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
	dropKeyless   = "pcb cannot send from the invited address: its key is not unlocked"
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
	keyless bool   // the invited address has no unlocked key: pcb cannot send from it
	drop    string // why the answer no longer holds, "" when it does
}

// standing reads in's rows again from Proton and says whether its answer
// still holds. It does not when the row is gone, the account is not invited
// on it any more, the organizer raised its SEQUENCE, or the row's status is
// neither the one before the answer nor the answer: another one was given
// elsewhere. A read that fails, like rows that cannot be read, is an error
// and never a reason to drop. The calendar's lock is held.
func (l *Local) standing(ctx context.Context, w *write, in store.AnswerIntent) (standing, error) {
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
		s.keyless = k.Own(in.From) == nil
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
		return planError(err)
	})
	if err != nil || s.drop != "" {
		return s, err
	}
	switch {
	case s.now.MasterID != in.EventID:
		s.drop = dropGone
	case s.now.Sequence > in.Sequence:
		s.drop = dropChanged
	case s.now.Previous != in.Previous && s.now.Previous != s.now.Answer.Status():
		s.drop = dropElsewhere
	}
	return s, nil
}

// answersSwitch is the account's answers switch, or an error when state.json
// does not tell (answersOn reads that as off).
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
	return answerFailed(&WriteRefusal{Code: RefuseReplyNotSent, Status: http.StatusBadGateway,
		Reason: "the reply to the organizer could not be sent, so the answer was not recorded"}, "answer again; pcb's log says why it was not sent")
}

// endNotSent ends in with a reply-not-sent entry that says why, from res.
func (l *Local) endNotSent(ctx context.Context, in store.AnswerIntent, res mail.Result) error {
	detail := answerCause(res.Cause)
	if res.DraftLeft {
		detail += "; its draft is still in Proton Mail"
	}
	l.serveLog().Warn("an answer's reply was not sent: nothing was recorded", "calendar", in.CalendarID, "step", in.Step, "cause", detail, "draft_left", res.DraftLeft)
	return l.removeIntent(ctx, in, l.activity(in, store.ActivityReplyNotSent, detail))
}

// replyUnknown keeps in, whose email may have left: RefuseReplyOutcomeUnknown.
func (l *Local) replyUnknown(ctx context.Context, in *store.AnswerIntent, res mail.Result) error {
	detail := answerCause(res.Cause)
	l.serveLog().Warn("an answer's reply may have been sent: nothing more is written until pcb knows", "calendar", in.CalendarID, "cause", detail)
	l.postponeAnswer(ctx, in, store.ActivityReplyOutcomeUnknown, detail)
	return outcomeUnknown()
}

// answerPending keeps in, whose email left but whose status is not recorded.
func (l *Local) answerPending(ctx context.Context, in *store.AnswerIntent, cause error) {
	detail := answerCause(cause)
	l.serveLog().Warn("an answer could not be recorded yet", "calendar", in.CalendarID, "cause", detail)
	l.postponeAnswer(ctx, in, store.ActivityStatusPending, detail)
}

// postponeAnswer sets in's next try, with an activity entry.
func (l *Local) postponeAnswer(ctx context.Context, in *store.AnswerIntent, kind store.ActivityKind, detail string) {
	err := l.advanceAnswer(ctx, in, l.activity(*in, kind, detail), func(n *store.AnswerIntent) {
		n.NextTry = l.o.Now().Add(answerBackoff(n.Attempts))
	})
	if err != nil {
		l.serveLog().Warn("an unfinished answer's next try could not be recorded", "calendar", in.CalendarID)
	}
}

// answerCause says in a few fixed words why a step of an answer failed:
// Proton's status and code, never its text, which may quote an address.
func answerCause(err error) string {
	var (
		ae *api.Error
		ne net.Error
		ue *url.Error
	)
	switch {
	case errors.As(err, &ae):
		return fmt.Sprintf("Proton answered HTTP %d, code %d", ae.Status, ae.Code)
	case errors.Is(err, api.ErrSessionEnded):
		return "the Proton session ended"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne), errors.As(err, &ue),
		errors.Is(err, events.ErrAmbiguous), errors.Is(err, mail.ErrAmbiguous):
		return "Proton gave no usable answer"
	case errors.Is(err, ErrWriteNotConfirmed):
		return "Proton does not show it yet"
	}
	return "pcb could not prepare it"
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
