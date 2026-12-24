package service

// The tries of the unfinished saves of meetings beside their schedule (ruling R50):
// when Proton can be reached again, and when another save of the meeting waits.

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// askInviteAgain is the least time between two tries of a run that saves ask for,
// and what a save refused meanwhile is told to wait.
const askInviteAgain = 30 * time.Second

// inviteAsks are the runs, by ID, that inviteLoop is asked to try now.
type inviteAsks struct {
	mu  sync.Mutex
	at  map[string]time.Time // when each was last asked for
	due map[string]bool      // those not tried since
}

// add asks for the run id at now, and reports whether it did: not when it was
// asked for less than askInviteAgain ago, unless force.
func (a *inviteAsks) add(id string, now time.Time, force bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.at == nil {
		a.at, a.due = map[string]time.Time{}, map[string]bool{}
	}
	maps.DeleteFunc(a.at, func(_ string, at time.Time) bool { return now.Sub(at) >= askInviteAgain })
	if _, asked := a.at[id]; asked && !force {
		return false
	}
	a.at[id], a.due[id] = now, true
	return true
}

func (a *inviteAsks) has(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.due[id]
}

// take is has, and the run is no longer asked for.
func (a *inviteAsks) take(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	due := a.due[id]
	delete(a.due, id)
	return due
}

// askInvite makes inviteLoop try the run id now, whatever its next try, which stays
// as it is; force: although it was asked for a moment ago.
func (l *Local) askInvite(id string, force bool) {
	if l.inviteAsks.add(id, l.o.Now(), force) {
		l.wakeInvites()
	}
}

// askedKey marks the context of a try that was only asked for.
type askedKey struct{}

// askedFor reports whether ctx is of a try that was only asked for: it neither
// counts nor changes when the next one is, so that asking uses up no try.
func askedFor(ctx context.Context) bool { return ctx.Value(askedKey{}) != nil }

// retryOffline has inviteLoop take up the runs of log whose last try did not reach
// Proton, now that a pass got through to it, and those that are due: the timer
// stands still while the machine sleeps.
func (l *Local) retryOffline(log store.InviteLog) {
	for _, r := range log.Runs {
		switch {
		case !r.GivenUp.IsZero():
		case r.Offline:
			l.askInvite(r.ID, true)
		case !l.o.Now().Before(r.NextTry):
			l.wakeInvites()
		}
	}
}
