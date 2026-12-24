package service_test

// The write of a save made again by inviteLoop: what it looks up first, and when
// it ends (ruling R46).

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// A meeting of 95 guests: a save that invites them all lands, and so does its
// write made again after a restart. The lookups it needs have their own budget
// and leave the calendar free (ruling R46).
func TestInviteCrowdIsWritten(t *testing.T) {
	t.Parallel()
	guests := crowd(95)
	lines := make([]string, len(guests))
	for i, g := range guests {
		lines[i] = sent(g)
	}
	a := newInviteRig(t, inviteOptions{guests: []string{bob}, seed: withDora})
	body := adding(a.body(t), lines...)
	// A lookup made within the write's own budget spends it, as those of 95
	// guests do at the client's rate.
	var (
		mu     sync.Mutex
		spend  func()
		free   sync.Once
		failed atomic.Bool
	)
	watched := func() {
		a.svc.OnInviteBudget(func(stage string, end func()) {
			mu.Lock()
			defer mu.Unlock()
			if spend = nil; stage == "write" {
				spend = end
			}
		})
	}
	watched()
	slow := func(first func(*http.Request) (*http.Response, error)) func(*http.Request) (*http.Response, error) {
		return func(req *http.Request) (*http.Response, error) {
			if isLookup(req) {
				mu.Lock()
				end := spend
				mu.Unlock()
				if end != nil {
					end()
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				free.Do(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					unlock, err := a.svc.LockCalendar(ctx, a.cal)
					if err != nil {
						t.Errorf("the calendar's lock is held during the lookups: %v", err)
						return
					}
					unlock()
				})
			}
			return first(req)
		}
	}
	fails := a.failingSync(0, false)
	a.hook(nil, slow(func(req *http.Request) (*http.Response, error) {
		res, err := fails(req)
		if res != nil {
			failed.Store(true)
		}
		return res, err
	}))
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	if !failed.Load() {
		t.Fatal("precondition: the first write did not fail")
	}
	a.stop(t)
	free = sync.Once{}
	a.restarted(t, func() {
		watched()
		a.hook(nil, slow(func(*http.Request) (*http.Response, error) { return nil, nil }))
	})
	if got := a.waited(t, 3); len(got) != 0 {
		t.Errorf("the worker waited %v, want the save finished at once", got)
	}
	a.wantSettled(t)
	if got := len(a.held(t).guests()); got != 96 {
		t.Errorf("Proton holds %d guests, want 96", got)
	}
	if got := a.emails(); len(got) != 1 {
		t.Errorf("%d emails, want one", len(got))
	}
	wantAnswer(t, a.save(t, title3(t, a.body(t))), http.StatusNoContent, "") // a first save to them all lands too
}

// A write whose preparation always outlasts its budget is given up as any other
// that fails (ruling R46).
func TestInviteWriteNeverPreparedIsGivenUp(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	a.svc.OnInviteBudget(func(stage string, end func()) {
		if stage == "write" {
			end()
		}
	})
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	if got, want := a.waited(t, service.GiveUpTries+3), schedule(service.GiveUpTries-1); !slices.Equal(got, want) {
		t.Errorf("the worker waited %d times, want %d", len(got), len(want))
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].GivenUp.IsZero() {
		t.Errorf("the journal holds %+v, want the save given up", r)
	}
}

// A save that never reached Proton again ends with its meeting.
func TestInviteOfflineEndsWithTheMeeting(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}})
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if a.isSync(req) {
			return nil, errReset
		}
		return nil, nil
	})
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	a.rests(t)
	a.hook(nil, func(*http.Request) (*http.Response, error) { return nil, errReset })
	if d := a.later(t, time.Unix(base, 0).Add(2*time.Hour).Sub(a.clk.Now())); d != 0 {
		t.Errorf("the worker waits %s once the meeting is over, want the save ended", d)
	}
	a.wantSettled(t)
	if got := a.lastDetail(t); !strings.Contains(got, "pcb stopped trying") {
		t.Errorf("the activity says %q, want that pcb stopped", got)
	}
}
