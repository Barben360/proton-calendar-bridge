package service_test

// The tries of an unfinished save beside its schedule (ruling R50), and those of an
// account that turned invites off.

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// refusedForNow is a save of the meeting refused as in flight: its Retry-After.
func (a *inviteRig) refusedForNow(t *testing.T) string {
	t.Helper()
	rec := a.save(t, title3(t, a.body(t)))
	wantAnswer(t, rec, http.StatusServiceUnavailable, "invitation-in-flight")
	return rec.Header().Get("Retry-After")
}

// tries is how many writes of a meeting pcb has made or tried, the worker's
// included once it has nothing more to do now.
func (a *inviteRig) tries(t *testing.T) int {
	t.Helper()
	a.later(t, 0)
	n := 0
	for _, w := range a.order() {
		if w == "sync" {
			n++
		}
	}
	return n
}

// sealed is the journal's file as it is.
func (a *inviteRig) sealed(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(a.dirs.State, "invites.sealed"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Ruling R50: a save kept from Proton by the network is finished as soon as a
// pass gets through, not at its next try.
func TestInviteBackOnline(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	body := a.body(t)
	var mu sync.Mutex
	down := false
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		down = true
		return send()
	}, func(*http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return nil, errReset
		}
		return nil, nil
	})
	wantAnswer(t, a.save(t, titled(body)), http.StatusNoContent, "")
	if got := a.waited(t, 4); !slices.Equal(got, schedule(4)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(4))
	}
	a.hook(nil, nil)
	a.s.next(t, false)
	if d := a.rests(t); d != 0 {
		t.Errorf("the worker waits %s once a pass got through, want the save finished", d)
	}
	a.wantSettled(t)
	wantAnswer(t, a.save(t, title3(t, a.body(t))), http.StatusNoContent, "")
}

// A pass takes up no save that Proton answered, nor asks for one more try of it.
func TestInvitePassLeavesTheSchedule(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}})
	a.hook(nil, syncFails(a, http.StatusInternalServerError, 0))
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	a.rests(t)
	before := a.tries(t)
	a.s.next(t, false)
	a.s.next(t, false)
	if got := a.tries(t) - before; got != 0 {
		t.Errorf("%d tries more, want none", got)
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].Attempts != 1 {
		t.Errorf("the journal holds %+v, want one try", r)
	}
}

// Ruling R50: a save refused as in flight has the other tried once more, at most
// every 30 s, without a change to its schedule, and is told to come back within
// two minutes.
func TestInviteInFlightAsksForATry(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	a.hook(nil, syncFails(a, http.StatusInternalServerError, 0))
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	if got := a.waited(t, 4); !slices.Equal(got, schedule(4)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(4))
	}
	next := a.runs(t).Runs[0].NextTry
	for i := range 3 {
		before := a.tries(t)
		if got := a.refusedForNow(t); got != "30" {
			t.Errorf("refusal %d: Retry-After %q, want 30", i+1, got)
		}
		a.rests(t)
		a.clk.advance(10 * time.Second)
		if got := a.refusedForNow(t); got != "30" {
			t.Errorf("refusal %d, again: Retry-After %q, want 30", i+1, got)
		}
		if got := a.tries(t) - before; got != 1 {
			t.Errorf("refused twice within 30 s: %d tries, want one", got)
		}
		a.clk.advance(20 * time.Second)
	}
	if r := a.runs(t).Runs[0]; r.Attempts != 4 || !r.NextTry.Equal(next) {
		t.Errorf("%d tries counted, the next at %s; want 4, and %s", r.Attempts, r.NextTry, next)
	}
	a.hook(nil, nil)
	a.refusedForNow(t)
	if d := a.rests(t); d != 0 {
		t.Errorf("the worker waits %s, want the save finished", d)
	}
	wantAnswer(t, a.save(t, title3(t, a.body(t))), http.StatusNoContent, "")
}

// With the invites switch off a wake takes a save at its next try only, and
// writes nothing in the journal when nothing changes.
func TestInviteSwitchOffKeepsTheSchedule(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}})
	a.hook(nil, syncFails(a, http.StatusInternalServerError, 0))
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	a.rests(t)
	setInvites(t, a.env, true, false)
	before := a.sealed(t)
	for range 3 {
		a.svc.WakeInvites()
		if d := a.rests(t); d != 30*time.Second {
			t.Errorf("the worker waits %s, want 30s", d)
		}
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].Attempts != 1 {
		t.Errorf("the journal holds %+v, want one try", r)
	}
	if a.sealed(t) != before {
		t.Error("the journal was written again, and nothing changed")
	}
	a.hook(nil, nil)
	if d := a.later(t, 30*time.Second); d != 0 {
		t.Errorf("the worker waits %s, want the save finished", d)
	}
	a.wantSettled(t)
}
