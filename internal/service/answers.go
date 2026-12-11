package service

// Running an answer to an invitation (design §6.3 and §6.4): Local.answer
// takes a planned answer (answerplan.go) through upgrade, REPLY email,
// attendee status and alarms, in that order, and says how it went. One
// answer of the account runs at a time (answerMu). Each step is recorded in
// answers.sealed before it is taken, so that what this process leaves
// unfinished can be finished later without a second email: an email that may
// have left is only ever read back (mail.Resolve), never sent again.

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
// background.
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
//     one is waited for;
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
// intent.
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
	a, master, err := l.answerNow(pre, w, uid, a)
	if err != nil {
		return AnswerOutcome{}, l.unsent(ctx, pre, calID, err)
	}
	if !strings.EqualFold(a.Organizer, organizer) {
		return AnswerOutcome{}, preconditionFailed() // rcp is another person's
	}
	if a.Previous == a.Answer.Status() {
		if len(personal) > 0 {
			err = l.executePersonal(ctx, w, uid, personal)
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
	if lookupErr != nil {
		return AnswerOutcome{}, l.replyNotSent(ctx, &in, mail.Result{Cause: lookupErr})
	}
	in.ProtonOrganizer = rcp.Internal
	if err := l.updateAnswers(ctx, func(log *store.AnswerLog) error { log.Intents = append(log.Intents, in); return nil }); err != nil {
		return AnswerOutcome{}, err
	}
	if a.Upgrade {
		if err := l.upgradeInvitation(run, w, master, a.From); err != nil {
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
	if err := l.recordAnswer(ctx, in, personal); err != nil {
		l.answerPending(ctx, &in, err)
		return out, nil
	}
	out.Recorded = true
	if err := l.removeIntent(ctx, in, nil); err != nil {
		l.serveLog().Warn("a recorded answer could not be removed from the answers in progress", "calendar", calID)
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
	}
	return AnswerOutcome{Reply: replyOf(in.NoReply)}, nil
}

// answerNow is a built again from the rows Proton holds now, its NoReply
// kept, and the master row it is for. The cache alone would not do: it may
// miss the answer before this one (its rows could not be stored), and a
// second email would leave. The rows are stored like any refresh's, their
// pins left as first seen: an answer sends no part, so a changed packet does
// not refuse it (preparePut), and stays untrusted. An event gone meanwhile,
// or, when a.Seen, no longer the meeting answered (sameMeeting), is
// ErrPreconditionFailed: the client reads again.
func (l *Local) answerNow(ctx context.Context, w *write, uid string, a AnswerWrite) (AnswerWrite, cache.StoredRow, error) {
	fresh, err := l.listRows(ctx, w, uid)
	if err != nil {
		return AnswerWrite{}, cache.StoredRow{}, err
	}
	if err = l.fault("refresh"); err == nil {
		err = l.storeRows(ctx, w, uid, fresh)
	}
	if err != nil {
		return AnswerWrite{}, cache.StoredRow{}, err
	}
	st, err := l.read(ctx, w, uid, "")
	if err != nil {
		return AnswerWrite{}, cache.StoredRow{}, err
	}
	if !st.live {
		return AnswerWrite{}, cache.StoredRow{}, preconditionFailed()
	}
	own := l.ownAddresses() // before withKeys: it takes the keys' lock itself
	var now AnswerWrite
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		var err error
		if now, err = answerWriteFor(OpenGroup(st.group, k), a.Answer, a.From, own); err != nil {
			return planError(err)
		}
		return nil
	})
	if err != nil {
		return AnswerWrite{}, cache.StoredRow{}, err
	}
	if a.Seen && !a.sameMeeting(now) {
		return AnswerWrite{}, cache.StoredRow{}, preconditionFailed()
	}
	now.NoReply = a.NoReply
	i := slices.IndexFunc(st.group.Rows, func(r cache.StoredRow) bool { return r.ID == now.MasterID })
	return now, st.group.Rows[i], nil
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
	log, err := l.answers.Load()
	if err != nil {
		return nil, storeError(err, l.keyFile())
	}
	for i := range log.Intents {
		if in := &log.Intents[i]; in.CalendarID == calID && in.UID == uid {
			return in, nil
		}
	}
	return nil, nil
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
// entry when there is one. The log is left as it was on an error.
func (l *Local) advanceAnswer(ctx context.Context, in *store.AnswerIntent, entry *store.ActivityEntry, fn func(*store.AnswerIntent)) error {
	fn(in)
	return l.updateAnswers(ctx, func(log *store.AnswerLog) error {
		i := slices.IndexFunc(log.Intents, func(x store.AnswerIntent) bool { return x.ID == in.ID })
		if i < 0 {
			return errIntentGone
		}
		log.Intents[i] = *in
		if entry != nil {
			log.Activity = append(log.Activity, *entry)
		}
		return nil
	})
}

// removeIntent ends in, with the activity entry when there is one, and wakes
// the answers waiting for it. answerMu is held.
func (l *Local) removeIntent(ctx context.Context, in store.AnswerIntent, entry *store.ActivityEntry) error {
	err := l.updateAnswers(ctx, func(log *store.AnswerLog) error {
		log.Intents = slices.DeleteFunc(log.Intents, func(x store.AnswerIntent) bool { return x.ID == in.ID })
		if entry != nil {
			log.Activity = append(log.Activity, *entry)
		}
		return nil
	})
	if err != nil {
		return err
	}
	close(l.answerSettled)
	l.answerSettled = make(chan struct{})
	return nil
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

// mailCall is answerCall for a send or its read back, which never runs
// twice: the result says how it went, its Cause why it did not run.
func (l *Local) mailCall(ctx context.Context, account string, res mail.Result, op func(context.Context, *api.Client) mail.Result) mail.Result {
	err := l.answerCall(ctx, account, func(ctx context.Context, c *api.Client) error {
		res = op(ctx, c)
		return nil
	})
	if err != nil {
		res.Cause = err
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
// (mail.Send). When ctx ended during the send, the read back that Send makes
// on it cannot run: it is made here, within readBackTimeout. answerMu is
// held.
func (l *Local) sendReply(ctx context.Context, account string, in *store.AnswerIntent, event ical.Component, rcp mail.Recipient) mail.Result {
	_, ks := l.r.acquire()
	defer l.r.release(ks)
	if ks == nil || ks.account != account {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: errKeysDropped()}
	}
	from, kr, ok := ks.sender(in.From)
	if !ok {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: errors.New("the invited address has no unlocked key")}
	}
	msg, err := mail.BuildReply(mail.Reply{From: in.From, To: in.To, ProtonOrganizer: rcp.Internal,
		Answer: mail.Answer(in.Answer), Comment: in.Comment, Event: event, Now: l.o.Now()})
	if err != nil {
		return mail.Result{Outcome: mail.OutcomeNotSent, Cause: err}
	}
	l.answerRate.add(l.o.Now())
	res := l.mailCall(ctx, account, mail.Result{Outcome: mail.OutcomeNotSent}, func(ctx context.Context, c *api.Client) mail.Result {
		return mail.Send(ctx, c, from, kr, in.To, rcp, msg, in.DraftID, answerJournal{l, in}, l.o.Now)
	})
	if res.Outcome == mail.OutcomeUnknown && ctx.Err() != nil {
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

// recordAnswer writes in's answer on the account's attendee of the master
// row, status 0 on each exception row, then the alarms personal, and reads
// the rows back into the cache. It is nil only when the rows read back hold
// all of it, whatever Proton answered: every write may be repeated. It runs
// even when ctx is cancelled, within readBackTimeout.
func (l *Local) recordAnswer(ctx context.Context, in store.AnswerIntent, personal []PersonalWrite) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readBackTimeout)
	defer cancel()
	w, err := l.beginWrite(ctx, in.CalendarID)
	if err != nil {
		return err
	}
	defer w.unlock()
	now := l.o.Now().Unix()
	failed := l.answerCall(ctx, w.account, func(ctx context.Context, c *api.Client) error {
		if err := events.PutAttendeeStatus(ctx, c, in.CalendarID, in.EventID, in.AttendeeID, mail.Answer(in.Answer).Status(), now); err != nil {
			return err
		}
		for _, x := range in.Exceptions {
			if err := events.PutAttendeeStatus(ctx, c, in.CalendarID, x.EventID, x.AttendeeID, events.StatusNeedsAction, now); err != nil {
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
		return errors.Join(failed, err)
	}
	stored := l.fault("store")
	if stored == nil {
		stored = l.storeRows(ctx, w, in.UID, rows)
	}
	if !answerHeld(in, rows) || !personalHeld(personal, rows) {
		return errors.Join(failed, notConfirmed())
	}
	l.clearHuman(hvWrite)
	if stored != nil {
		w.log.Warn("an answer was recorded but the cache could not store it; the next sync pass will", "calendar", w.calID)
	}
	return nil
}

// answerHeld reports whether rows, read back, hold in's answer, and status 0
// on its exception rows.
func answerHeld(in store.AnswerIntent, rows []events.Row) bool {
	holds := func(eventID, attendeeID string, status int) bool {
		i := slices.IndexFunc(rows, func(r events.Row) bool { return r.ID == eventID })
		if i < 0 {
			return false
		}
		var f struct{ Attendees []rowAttendee }
		return json.Unmarshal(rows[i].Raw, &f) == nil &&
			slices.ContainsFunc(f.Attendees, func(a rowAttendee) bool { return a.ID == attendeeID && a.Status == status })
	}
	return holds(in.EventID, in.AttendeeID, mail.Answer(in.Answer).Status()) &&
		!slices.ContainsFunc(in.Exceptions, func(x store.IntentAttendee) bool {
			return !holds(x.EventID, x.AttendeeID, events.StatusNeedsAction)
		})
}

// replyNotSent ends in, whose email did not leave and will not:
// RefuseReplyNotSent. If the log cannot be written, the intent may still be
// resumed, and its email sent, later: the outcome is then unknown.
func (l *Local) replyNotSent(ctx context.Context, in *store.AnswerIntent, res mail.Result) error {
	detail := answerCause(res.Cause)
	if res.DraftLeft {
		detail += "; its draft is still in Proton Mail"
	}
	l.serveLog().Warn("an answer's reply was not sent: nothing was recorded", "calendar", in.CalendarID, "step", in.Step, "cause", detail, "draft_left", res.DraftLeft)
	if err := l.removeIntent(ctx, *in, l.activity(*in, store.ActivityReplyNotSent, detail)); err != nil {
		l.serveLog().Warn("an answer that was not sent could not be dropped", "calendar", in.CalendarID)
		return outcomeUnknown()
	}
	return answerFailed(&WriteRefusal{Code: RefuseReplyNotSent, Status: http.StatusBadGateway,
		Reason: "the reply to the organizer could not be sent, so the answer was not recorded"}, "answer again; pcb's log says why it was not sent")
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
