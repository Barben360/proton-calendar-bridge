package service

// The tries of the unfinished saves of meetings beside their schedule (ruling R50):
// when Proton can be reached again, and when another save of the meeting waits.

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// askInviteAgain is the least time between two tries of a run that saves ask for,
// and what a save refused meanwhile is told to wait.
const askInviteAgain = 30 * time.Second

// inviteAsks are the runs, by ID, that inviteLoop is asked to try now.
type inviteAsks struct {
	mu  sync.Mutex
	at  map[string]time.Time // when each was last asked for
	due map[string]bool      // those not tried since: whether passes alone ask
	// passed is when a pass last got through to Proton.
	passed time.Time
	hangs  map[string]inviteHangs
}

// inviteHangs are the last tries of a run that passes asked for, each cut short by
// its own budget with no answer of Proton's: how many in a row, and when the last
// ended. Each held up all that is sent for the account meanwhile.
type inviteHangs struct {
	n  int
	at time.Time
}

// add asks for the run id at now, and reports whether it did: not when it was
// asked for less than askInviteAgain ago, unless a pass asks (byPass).
func (a *inviteAsks) add(id string, now time.Time, byPass bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.at == nil {
		a.at, a.due = map[string]time.Time{}, map[string]bool{}
	}
	maps.DeleteFunc(a.at, func(_ string, at time.Time) bool { return now.Sub(at) >= askInviteAgain })
	if _, asked := a.at[id]; asked && !byPass {
		return false
	}
	passes, due := a.due[id]
	a.at[id], a.due[id] = now, byPass && (passes || !due)
	return true
}

func (a *inviteAsks) has(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, due := a.due[id]
	return due
}

// take is has, and the run is no longer asked for. byPass: passes alone asked.
func (a *inviteAsks) take(id string) (due, byPass bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	byPass, due = a.due[id]
	delete(a.due, id)
	return due, byPass
}

// tried notes how the try t of the run id ended, at now (hangs).
func (a *inviteAsks) tried(id string, t *inviteTry, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case t.heard.Load():
		delete(a.hangs, id)
	case t.byPass && t.hung:
		if a.hangs == nil {
			a.hangs = map[string]inviteHangs{}
		}
		a.hangs[id] = inviteHangs{a.hangs[id].n + 1, now}
	}
}

// spaced reports whether a pass may ask for the run id at now: at once, then
// later and later after each of its tries that hung (answerBackoff).
func (a *inviteAsks) spaced(id string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	h, hung := a.hangs[id]
	return !hung || !now.Before(h.at.Add(answerBackoff(h.n-1)))
}

// askInvite makes inviteLoop try the run id now, whatever its next try, which stays
// as it is: such a try uses up none of the run's (postponeRun). byPass: a pass asks,
// although it was asked for a moment ago.
func (l *Local) askInvite(id string, byPass bool) {
	if l.inviteAsks.add(id, l.o.Now(), byPass) {
		l.wakeInvites()
	}
}

// inviteTry is one try of a run by inviteLoop, or by the save that makes it.
type inviteTry struct {
	asked  bool // only asked for (askInvite): its next scheduled try is not due
	passed bool // a pass got through to Proton since the last scheduled try
	lost   bool // it asked for a draft, and Proton did not say whether it made it
	byPass bool // passes alone asked for it
	hung   bool // its budget ended it, or the time a request may take
	// answered: Proton answered something since the run is at its step; heard: since
	// the try began.
	answered, heard atomic.Bool
}

type inviteTryKey struct{}

// withTry is ctx for a try of a run, which notes in t what Proton answers.
func withTry(ctx context.Context, t *inviteTry) context.Context {
	return api.WithAnswers(context.WithValue(ctx, inviteTryKey{}, t), func() {
		t.answered.Store(true)
		t.heard.Store(true)
	})
}

// tryOf is the try ctx is of, a blank one when it is of none.
func tryOf(ctx context.Context) *inviteTry {
	if t, ok := ctx.Value(inviteTryKey{}).(*inviteTry); ok {
		return t
	}
	return &inviteTry{}
}

// failed is what err, which ended the try on ctx, says of the run (ruling R52).
// counts: against it (giveUpTries); not when Proton answered nothing, unless a
// pass got through since the last scheduled one, as then only this call hangs.
// offline: it was cut short, so the next pass that gets through has it tried again.
func (t *inviteTry) failed(ctx context.Context, err error) (counts, offline bool) {
	switch {
	case err == nil, ctx.Err() != nil, errors.Is(err, mail.ErrUnsentYet), errors.Is(err, errDraftNotDue):
		return false, false
	case errors.Is(err, ErrHumanVerification):
		return true, false
	case errors.Is(err, errKeysGone), errors.Is(err, ErrCalendarPending), errors.Is(err, ErrNotServing), errorClass(err) == classSession:
		return false, true // pcb had no session or no keys to ask with
	case errors.Is(err, ErrWriteNotSent), unreached(ctx, err):
		return t.answered.Load() || t.passed, true
	}
	return true, false
}

// waitedOut reports whether err, which ended the try on ctx, is time that ran out,
// not a failure told at once.
func waitedOut(ctx context.Context, err error) bool {
	var ne net.Error
	return ctx.Err() == nil && (errors.Is(err, ErrWriteNotSent) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout())
}

// errDraftNotDue is why an email is not tried beside the schedule: Proton did not
// say whether it made its last draft, and each such try may leave one more.
var errDraftNotDue = errors.New("its draft is asked for again at the next scheduled try")

// passedSince reports whether a pass got through to Proton since the last scheduled
// try of r: those a pass asks for come right after it.
func (a *inviteAsks) passedSince(r *store.InviteRun) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.passed.After(r.Tried)
}

// retryOffline has inviteLoop take up the runs of log whose last try was cut short
// of an answer of Proton's, now that a pass got through to it, but less and less
// often while such tries hang (inviteAsks.spaced); and those that are due: the
// timer stands still while the machine sleeps.
func (l *Local) retryOffline(log store.InviteLog) {
	l.inviteAsks.mu.Lock()
	l.inviteAsks.passed = l.o.Now()
	maps.DeleteFunc(l.inviteAsks.hangs, func(id string, _ inviteHangs) bool {
		return !slices.ContainsFunc(log.Runs, func(r store.InviteRun) bool { return r.ID == id })
	})
	l.inviteAsks.mu.Unlock()
	for _, r := range log.Runs {
		switch {
		case !r.GivenUp.IsZero():
		case r.Offline && l.inviteAsks.spaced(r.ID, l.o.Now()):
			l.askInvite(r.ID, true)
		case !l.o.Now().Before(r.NextTry):
			l.wakeInvites()
		}
	}
}
