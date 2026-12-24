package service

import (
	"context"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/auth"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// SessionClient exposes the stored session's client so tests can tell a
// reused client from a new one.
func (l *Local) SessionClient(ctx context.Context) (*api.Client, error) {
	c, _, _, err := l.session(ctx)
	return c, err
}

// HasCachedClient reports whether a session client is cached.
func (l *Local) HasCachedClient() bool {
	l.cmu.Lock()
	defer l.cmu.Unlock()
	return l.cached != nil
}

// Decrypts counts the rows decrypted so far.
func (l *Local) Decrypts() int64 { return l.r.decrypts.Load() }

// HasKeys reports whether unlocked keys are held.
func (l *Local) HasKeys() bool {
	l.r.kmu.RLock()
	defer l.r.kmu.RUnlock()
	return l.r.ks != nil
}

// BeforeKeyLoad makes fn run as each key load starts (set it before any
// read).
func (l *Local) BeforeKeyLoad(fn func()) { l.r.beforeLoad = fn }

// SetTouchHook observes background touches: f gets "start" and "done" with
// the client ID. Set it before the first CheckClient.
func (l *Local) SetTouchHook(f func(phase, id string)) { l.touchHook = f }

// WaitTouches waits for the background touches started so far. Each one is
// counted before the check that starts it returns, so a test calling this
// after its checks finds no touch left to rewrite clients.json.
func (l *Local) WaitTouches() { l.twg.Wait() }

// SetTouchTimeout sets how long a background touch may wait for the clients lock.
func (l *Local) SetTouchTimeout(d time.Duration) { l.touchTimeout = d }

// AddressKeyTags exposes the address-key tags of u.
func AddressKeyTags(u *keys.Unlocked) []string { return addressKeyTags(u) }

// OnWriteWait makes fn run when a write finds its calendar's lock taken (by
// another write or the syncer's pass of the calendar), before it waits. Set
// it before Serve.
func (l *Local) OnWriteWait(fn func(calID string)) { l.cals.waiting = fn }

// LockCalendar takes calendar calID's write lock, as a write or the
// syncer's pass of the calendar does.
func (l *Local) LockCalendar(ctx context.Context, calID string) (func(), error) {
	return l.cals.lock(ctx, calID, nil)
}

// SetPreSendBudget sets how long a write may take before its Sync call
// (preSendBudget in production). Set it before Serve.
func (l *Local) SetPreSendBudget(d time.Duration) { l.preSend = d }

// SetWriteFault makes fn fail a write's cache steps: stage "pin" (the rows
// Proton answered as created, before the read-back), "store" (the rows
// read back), "refresh" (an answer's, before it is planned), "aliases" (any
// save of aliases.sealed), "aliases-load" (its reads by the reading of the
// emails, once done) and "aliases-read" (its read for the calendar's reads,
// once done); a nil return lets the step run. Set it before Serve.
func (l *Local) SetWriteFault(fn func(stage string) error) { l.writeFault = fn }

// SetInviteFault makes fn fail the writes of the invitations' journal that a
// save or its run makes, given what each would hold; a nil return lets it
// write. Set it while no save runs.
func (l *Local) SetInviteFault(fn func(store.InviteLog) error) { l.inviteFault = fn }

// SetInviteRecords sets how long the records of a save that emails guests may
// take together. Set it while no save runs.
func (l *Local) SetInviteRecords(d time.Duration) { l.records = d }

// ForgetNotTold is what turning the invites switch off does, once state.json
// says so.
func (l *Local) ForgetNotTold(ctx context.Context) error { return l.dropNotTold(ctx) }

// OnForgetWait makes fn run when ForgetNotTold is about to take the lock of the
// invitations' journal. Set it while neither it nor the worker runs.
func (l *Local) OnForgetWait(fn func()) { l.dropHook = fn }

// HasAlias reports whether the event uid has an alias record.
func (l *Local) HasAlias(uid string) bool {
	_, ok := l.aliasFor(uid)
	return ok
}

// SetAliasTimer replaces the timer of a reading of the alias invitations: f
// gets the reading's budget and what cuts it. Set it before Serve.
func (l *Local) SetAliasTimer(f func(budget time.Duration, cut func())) {
	l.aliasAfter = func(d time.Duration, cut func()) func() bool {
		f(d, cut)
		return func() bool { return true }
	}
}

// UnpacedCalls lifts the pace of the requests to Proton. Set it before any.
func (l *Local) UnpacedCalls() { l.pace = rate.NewLimiter(rate.Inf, 1) }

// ErrorClass exposes errorClass.
func ErrorClass(err error) string { return errorClass(err) }

// MapError exposes mapError with no key file named: the mapped error carries
// its class, as a pass's failure does.
func MapError(err error) error { return mapError(err, "") }

// WakePending reports whether a wake waits in Serve's channel, not yet taken
// by the loop.
func (l *Local) WakePending() bool {
	v := l.liveState()
	return v != nil && len(v.wake) > 0
}

// WakesSent counts the wakes Serve's loop was sent (a request that found it idle).
func (l *Local) WakesSent() int64 {
	if v := l.liveState(); v != nil {
		return v.wakes.Load()
	}
	return 0
}

// OnHumanNeeded makes f run when a needs-login mark is decided (state.json
// still describes the failed login), before it is written. Set it before
// the first call.
func (l *Local) OnHumanNeeded(f func()) { l.humanHook = f }

// SetStateTimeout bounds humanNeeded's wait for state.lock.
func (l *Local) SetStateTimeout(d time.Duration) { l.stateTimeout = d }

// OnLoginCheck makes f run at each login check of a Serve waiting for a
// login (the first one, each poll and each wake). Set it before Serve.
func (l *Local) OnLoginCheck(f func()) { l.checkHook = f }

// AfterRelogin makes f run when an op's relogin returned, before the op runs
// again.
func (l *Local) AfterRelogin(f func()) { l.afterRelogin = f }

// OnWipe makes f run in Logout just before the local wipe.
func (l *Local) OnWipe(f func()) { l.wipeHook = f }

// BeforeServe makes f run each time a Serve waiting for a login found one
// ready, before it opens the cache. Set it before Serve.
func (l *Local) BeforeServe(f func()) { l.serveHook = f }

// SetLoginPollTimer replaces the timer between two login checks: f gets the
// interval and returns the channel that ends the wait. Set it before Serve.
func (l *Local) SetLoginPollTimer(f func(d time.Duration) <-chan time.Time) { l.pollHook = f }

// ServingHandle reports whether Serve holds its cache handle for the reads.
func (l *Local) ServingHandle() bool {
	l.smu.RLock()
	defer l.smu.RUnlock()
	return l.served != nil
}

// SkipSRP makes Login take its session from session (tokens and user ID of
// the username's account) instead of SRP; all that follows SRP runs as usual.
// The password and any CAPTCHA are not checked. nil restores SRP.
func (l *Local) SkipSRP(session func(username string) (api.Tokens, string)) {
	if session == nil {
		l.skipSRP = nil
		return
	}
	l.skipSRP = func(username string) *auth.Pending {
		tok, id := session(username)
		return auth.Resume(l.mgr, tok, id)
	}
}

// SkipReloginSRP makes the unattended relogins take what SRP would answer
// from relogin, called under the login guard where SRP would run: a
// session (its tokens and user ID; all that follows SRP runs as usual), or
// an error as auth.Begin's (CaptchaError: Proton asks for a CAPTCHA). The
// stored password is not checked. nil restores SRP. Set it before the
// relogin.
func (l *Local) SkipReloginSRP(relogin func(username string) (api.Tokens, string, error)) {
	if relogin == nil {
		l.skipRelogin = nil
		return
	}
	l.skipRelogin = func(username string) (*auth.Pending, error) {
		tok, id, err := relogin(username)
		if err != nil {
			return nil, err
		}
		return auth.Resume(l.mgr, tok, id), nil
	}
}

// CaptchaError is the error a login's SRP step returns when Proton asks for
// a CAPTCHA, its verification URL and token as given.
func CaptchaError(url, token string) error { return &auth.CaptchaError{URL: url, Token: token} }

// SetKeyPassHook makes fn see the key passphrase a login derives, before it
// is sealed (to check that it is zeroed after). Set it before Login.
func (l *Local) SetKeyPassHook(fn func(keyPass []byte)) { l.keyPassHook = fn }

// SkipSRP makes the logins of every Local the Hub holds or opens take their
// session from session instead of SRP, as Local.SkipSRP does. nil restores
// SRP.
func (h *Hub) SkipSRP(session func(username string) (api.Tokens, string)) {
	h.mu.Lock()
	h.onOpen = func(l *Local) { l.SkipSRP(session) }
	locals := make([]*Local, 0, len(h.accounts))
	for _, a := range h.accounts {
		locals = append(locals, a.local)
	}
	h.mu.Unlock()
	for _, l := range locals {
		l.SkipSRP(session)
	}
}

// LocalOf is the Local of the Hub's account id, nil if none.
func (h *Hub) LocalOf(id string) *Local {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a, ok := h.accounts[id]; ok {
		return a.local
	}
	return nil
}

// OnPark makes f run each time a serve loop parked its account (after
// a.loop is cleared, before the loop reports ServeStopped and its end is
// signalled). Set it before Serve.
func (h *Hub) OnPark(f func(id string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onPark = f
}

// SyncLockRetry is how long a loop waits before it takes a held sync.lock
// again.
const SyncLockRetry = syncLockRetry

// KeyringRetry is how long a loop waits before it asks a locked desktop
// keyring again.
const KeyringRetry = keyringRetry

// SetRenderBudget sets how many objects one agenda call may render (set it
// before the call).
func (l *Local) SetRenderBudget(n int) { l.agendaBudget = n }

// AlsoOnOpen makes f run on every Local the Hub holds now and opens later,
// after the hook SkipSRP set (call it after SkipSRP: SkipSRP replaces the
// hook).
func (h *Hub) AlsoOnOpen(f func(l *Local)) {
	h.mu.Lock()
	prev := h.onOpen
	h.onOpen = func(l *Local) {
		if prev != nil {
			prev(l)
		}
		f(l)
	}
	locals := make([]*Local, 0, len(h.accounts))
	for _, a := range h.accounts {
		locals = append(locals, a.local)
	}
	h.mu.Unlock()
	for _, l := range locals {
		f(l)
	}
}

// ChooseSealerOn exposes chooseSealerOn.
func ChooseSealerOn(goos, backend string, kr Keyring) (name, reason string, err error) {
	return chooseSealerOn(goos, backend, kr)
}

// ServeGuarded exposes serveGuarded.
var ServeGuarded = serveGuarded

// EnabledAddresses exposes enabledAddresses.
var EnabledAddresses = enabledAddresses

// AnswersSent makes the account's reply rate count n replies sent at at.
// Call it while no answer runs.
func (l *Local) AnswersSent(n int, at time.Time) {
	for range n {
		l.answerRate.add(at)
	}
}

// HoldAnswers takes the account's answer turn, as a running answer does.
func (l *Local) HoldAnswers(ctx context.Context) (func(), error) { return l.lockAnswers(ctx) }

// AnswerBackoff exposes answerBackoff.
func AnswerBackoff(attempt int) time.Duration { return answerBackoff(attempt) }

// Answer runs a as the background steps and the agents' tools do: on no
// version of the event a client saw, with no alarms of its own.
func (l *Local) Answer(ctx context.Context, calID, uid string, a AnswerWrite) (AnswerOutcome, error) {
	return l.answer(ctx, calID, uid, a, nil, "")
}

// OnAnswerWait makes fn run when an answer is about to wait for an
// unfinished one to settle. Set it while no answer runs.
func (l *Local) OnAnswerWait(fn func()) { l.answerWaiting = fn }

// OnPlan makes fn see the account's addresses each write is planned with
// (Defaults.Addresses). Set it while no write runs.
func (l *Local) OnPlan(fn func(addresses []string)) {
	l.defaultsHook = func(d Defaults) { fn(d.Addresses) }
}

// OnTell makes fn see what a save is about to tell a meeting's guests, every
// check passed: an "kind:to,to" per email, in order, the guests it skips and
// how each guest's email is sealed. Set it while no write runs.
func (l *Local) OnTell(fn func(emails, skipped []string, recipients map[string]mail.Recipient)) {
	l.tellHook = func(t telling) {
		var emails []string
		for _, g := range t.plan.Invite.Groups {
			kind := map[mail.InviteKind]string{mail.KindInvitation: "request", mail.KindUpdate: "update", mail.KindCancel: "cancel"}[g.Kind]
			emails = append(emails, kind+":"+strings.Join(g.To, ","))
		}
		fn(emails, t.skipped, t.book.recipients)
	}
}

// OnInviteBudget gives fn, as a meeting's save starts to wait for its turn
// ("turn"), its guests' lookups ("lookups") or what comes before the Sync call of
// the write its emails announced ("write"), what ends that step's budget at once.
// Set it while no write runs.
func (l *Local) OnInviteBudget(fn func(stage string, spend func())) { l.budgetHook = fn }

// SettleAnswer ends the unfinished answer id, as its background steps do.
func (l *Local) SettleAnswer(ctx context.Context, id string) error {
	release, err := l.lockAnswers(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.removeIntent(ctx, store.AnswerIntent{ID: id}, nil)
}

// SetAnswerSendBudget sets how long an answer's upgrade and email may take.
// Set it while no answer runs.
func (l *Local) SetAnswerSendBudget(d time.Duration) { l.answerSend = d }

// SetAnswerTimer replaces the timer of the unfinished answers' worker: f is
// called each time the worker has nothing more to do now, with the wait
// until its next try (0: no answer is unfinished), and returns the channel
// that ends the wait. Set it before Serve.
func (l *Local) SetAnswerTimer(f func(d time.Duration) <-chan time.Time) { l.answerTick = f }

// AnswerCause is answerCause, and ErrNotTried the cause of a call never made.
func AnswerCause(err error) string { return answerCause(err) }

var ErrNotTried = errNotTried

// HoldAlarms registers alarm writes to the rows eventIDs of uid, as an
// answer waiting for its turn does. left is the rows still to be written,
// release ends the hold.
func (l *Local) HoldAlarms(calID, uid string, eventIDs ...string) (left func() []string, release func()) {
	writes := make([]PersonalWrite, 0, len(eventIDs))
	for _, id := range eventIDs {
		writes = append(writes, PersonalWrite{EventID: id})
	}
	h := l.holdAlarms(calID, uid, writes)
	return func() []string {
		var out []string
		for _, p := range l.alarmsOf(h) {
			out = append(out, p.EventID)
		}
		return out
	}, func() { l.releaseAlarms(h) }
}

// ResumeInvite takes up the run the journal holds for the meeting uid of
// calendar calID, from its step, as inviteLoop does.
func (l *Local) ResumeInvite(ctx context.Context, calID, uid string) error {
	release, err := l.lockAnswers(ctx)
	if err != nil {
		return err
	}
	defer release()
	log, err := l.invites.Load()
	if err != nil {
		return err
	}
	for _, run := range log.Runs {
		if run.CalendarID == calID && run.UID == uid && run.GivenUp.IsZero() {
			return l.resumeInvite(ctx, &run)
		}
	}
	return errRunGone
}

// HoldInviteLoop, called before Serve, keeps the unfinished saves' worker from
// running: ResumeInvite takes up the runs.
func (l *Local) HoldInviteLoop(held bool) { l.inviteHeld = held }

// WakeInvites is what turning the invites switch off does to the unfinished
// saves' worker.
func (l *Local) WakeInvites() { l.wakeInvites() }

// SetInviteTimer replaces the timer of the unfinished saves' worker, as
// SetAnswerTimer the answers' one.
func (l *Local) SetInviteTimer(f func(d time.Duration) <-chan time.Time) { l.inviteTick = f }

// GiveUpTries and GiveUpRefusals expose when a run is given up.
const (
	GiveUpTries    = giveUpTries
	GiveUpRefusals = giveUpRefusals
)

// InviteFault is what SetInviteFault set.
func (l *Local) InviteFault() func(store.InviteLog) error { return l.inviteFault }
