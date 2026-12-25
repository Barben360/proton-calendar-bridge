package service_test

// The tries of an unfinished save beside its schedule (ruling R50), and those of an
// account that turned invites off.

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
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

// hanging has the first email of a's next save leave, and from then on each request
// of a save's that is names wait for an answer until the budget it is made in ends:
// no real time passes. Set it while no write runs; a.hook(nil, nil) ends it.
func (a *inviteRig) hanging(is func(*http.Request) bool) {
	var mu sync.Mutex
	var spend func()
	left := false
	a.svc.OnInviteBudget(func(_ string, end func()) {
		mu.Lock()
		defer mu.Unlock()
		spend = end
	})
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		left = true
		return send()
	}, func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		hangs, end := left && is(req), spend
		mu.Unlock()
		if !hangs {
			return nil, nil
		}
		end()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
}

func anyRequest(*http.Request) bool { return true }

// Ruling R52: a try that Proton answered nothing of does not count, though it was
// its budget that ended it, and the next pass that gets through has the save
// finished at once.
func TestInviteBackOnlineAfterAHang(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	a.hanging(anyRequest)
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	if got := a.waited(t, 4); !slices.Equal(got, schedule(4)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(4))
	}
	if r := a.runs(t).Runs[0]; r.Attempts != 0 || !r.Offline {
		t.Errorf("%d tries counted, offline %t; want none, offline", r.Attempts, r.Offline)
	}
	a.hook(nil, nil)
	a.s.next(t, false)
	if d := a.rests(t); d != 0 {
		t.Errorf("the worker waits %s once a pass got through, want the save finished", d)
	}
	a.wantSettled(t)
	if got := a.emails(); len(got) != 1 {
		t.Errorf("sent %v, want one email", got)
	}
}

// More than a day without an answer of Proton's gives up nothing.
func TestInviteLongHangGivesUpNothing(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	a.hanging(anyRequest)
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	if got, want := a.waited(t, service.GiveUpTries+10), schedule(service.GiveUpTries+10); !slices.Equal(got, want) {
		t.Errorf("the worker waited %d times, want %d", len(got), len(want))
	}
	if r := a.runs(t).Runs; len(r) != 1 || !r[0].GivenUp.IsZero() || r[0].Attempts != 0 {
		t.Errorf("the journal holds %+v, want the save in progress and no try counted", r)
	}
}

// Passes get through and only the save's own call hangs: each scheduled try after
// a pass counts, so that the save ends some day. Those a pass asks for do not.
func TestInviteOnlyItsCallHangs(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	a.hanging(a.isReadBack)
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "") // no pass before this try: not counted
	d, n := a.rests(t), 0
	for ; d != 0 && n < 2*service.GiveUpTries; n++ {
		if r := a.runs(t).Runs; len(r) != 1 || r[0].Attempts != n {
			t.Fatalf("after %d scheduled tries the journal holds %+v, want them counted", n, r)
		}
		a.clk.advance(time.Second)
		a.s.next(t, false)
		d = a.later(t, a.rests(t))
	}
	if n != service.GiveUpTries {
		t.Errorf("given up after %d scheduled tries, want %d", n, service.GiveUpTries)
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].GivenUp.IsZero() {
		t.Errorf("the journal holds %+v, want the save given up", r)
	}
}

// Proton answered some of the try before its budget ended: it counts, and the save
// is tried again after the next pass all the same.
func TestInviteCutShortAfterAnAnswer(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	a.answersThenHangs()
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	if got := a.waited(t, 4); !slices.Equal(got, schedule(4)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(4))
	}
	if r := a.runs(t).Runs[0]; r.Attempts != 4 {
		t.Errorf("%d tries counted, want 4", r.Attempts)
	}
	a.hook(nil, nil)
	a.s.next(t, false)
	if d := a.rests(t); d != 0 {
		t.Errorf("the worker waits %s once a pass got through, want the save finished", d)
	}
	a.wantSettled(t)
}

// answersThenHangs is hanging for the reads of the meeting's rows, but the first of
// each try is answered with a server error.
func (a *inviteRig) answersThenHangs() {
	var mu sync.Mutex
	reads := 0
	a.hanging(func(req *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if !a.isReadBack(req) {
			return false
		}
		reads++
		return reads%2 == 0
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	hangs := a.on
	a.on = func(req *http.Request) (*http.Response, error) {
		res, err := hangs(req)
		if res == nil && err == nil && a.isReadBack(req) {
			mu.Lock()
			defer mu.Unlock()
			if reads%2 == 1 {
				return protonSays(req, http.StatusServiceUnavailable, 0), nil
			}
		}
		return res, err
	}
}

// A try beside the schedule, asked for by a save or by a pass, asks for no other
// draft of an email whose last one Proton did not answer: the four it may ask for
// are the schedule's.
func TestInviteAskedTriesMakeNoDraft(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer func(*http.Request) (*http.Response, error)
		ask    func(*testing.T, *inviteRig)
	}{
		"a client that retries": {
			func(req *http.Request) (*http.Response, error) {
				return protonSays(req, http.StatusServiceUnavailable, 0), nil
			},
			func(t *testing.T, a *inviteRig) {
				for range 3 {
					a.clk.advance(31 * time.Second)
					a.refusedForNow(t)
					a.rests(t)
				}
			},
		},
		"a pass": {
			func(*http.Request) (*http.Response, error) { return nil, errReset },
			func(t *testing.T, a *inviteRig) {
				a.clk.advance(5 * time.Second)
				a.s.next(t, false)
				a.rests(t)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob, cat}, start: base + 30*24*3600})
			a.dies(t, adding(titled(dropping(t, a.body(t), bob)), sent(dora)), 1, isDraft)
			a.stop(t)
			var drafts atomic.Int32
			a.restarted(t, func() {
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					if !isDraft(req) {
						return nil, nil
					}
					drafts.Add(1)
					return tc.answer(req)
				})
			})
			a.later(t, a.rests(t))
			if got := drafts.Load(); got != 2 {
				t.Fatalf("precondition: %d drafts asked for, want the two of the schedule", got)
			}
			tc.ask(t, a)
			if got := drafts.Load(); got != 2 {
				t.Errorf("%d drafts asked for beside the schedule, want none", got-2)
			}
			a.hook(nil, nil)
			if d := a.later(t, a.runs(t).Runs[0].NextTry.Sub(a.clk.Now())); d != 0 {
				t.Errorf("the worker waits %s after its next scheduled try, want the save finished", d)
			}
			a.wantSettled(t)
			a.wantGuests(t, cat, dora)
			if got, want := a.emails(), []string{"cancel:" + bob, "update:" + cat, "request:" + dora}; !slices.Equal(got, want) {
				t.Errorf("sent %v, want %v", got, want)
			}
		})
	}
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

// A scheduled try that ends before it asks for the draft Proton did not answer
// leaves it to the next one, asked for or not: a computer that is offline whenever
// the schedule is due would never send the email.
func TestInviteLostDraftThenOffline(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob, cat}, start: base + 30*24*3600})
	a.dies(t, adding(titled(dropping(t, a.body(t), bob)), sent(dora)), 1, isDraft)
	a.stop(t)
	var drafts atomic.Int32
	loseDrafts := func() {
		a.hook(nil, func(req *http.Request) (*http.Response, error) {
			if isDraft(req) {
				drafts.Add(1)
				return nil, errReset
			}
			return nil, nil
		})
	}
	offline := func() {
		a.hook(nil, func(*http.Request) (*http.Response, error) { return nil, errReset })
	}
	pass := func() {
		a.clk.advance(5 * time.Second)
		a.s.next(t, false)
	}
	a.restarted(t, loseDrafts)
	d := a.rests(t)
	offline()
	a.later(t, d)
	loseDrafts()
	pass()
	a.rests(t)
	if n := drafts.Load(); n != 2 {
		t.Fatalf("%d drafts asked for, want one at the start and one once back online", n)
	}
	pass() // that one is lost too: the schedule's again
	d = a.rests(t)
	if n := drafts.Load(); n != 2 {
		t.Errorf("%d drafts asked for, want none before the next scheduled try", n)
	}
	offline()
	a.later(t, d)
	a.hook(nil, nil)
	pass()
	if d := a.rests(t); d != 0 {
		t.Errorf("the worker waits %s once a pass got through, want the save finished", d)
	}
	a.wantSettled(t)
	if got, want := a.emails(), []string{"cancel:" + bob, "update:" + cat, "request:" + dora}; !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	if h := a.wantGuests(t, cat, dora); h.value("SUMMARY") != "Planning v2" {
		t.Errorf("Proton holds %q, want the save", h.value("SUMMARY"))
	}
}

// A pass gets through every minute and the save's own call hangs: each try holds
// what is sent for the account until its budget ends, so those a pass asks for are
// further and further apart, until Proton answers one again. A save refused
// meanwhile still has one made at once.
func TestInvitePassesSpaceTriesThatHang(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	var mu sync.Mutex
	tries, answers, reads, refused := 0, false, 0, false
	a.hanging(func(req *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if !a.isReadBack(req) {
			return false
		}
		if refused { // the save to refuse reads the meeting first
			refused = false
			return false
		}
		tries++
		return true
	})
	a.mu.Lock()
	hangs := a.on
	a.on = func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		if reads++; !a.isReadBack(req) || !answers {
			reads = 0
		}
		answered := reads == 1 // then its budget ends
		mu.Unlock()
		if answered {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		}
		return hangs(req)
	}
	a.mu.Unlock()
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
	if got := a.waited(t, 4); !slices.Equal(got, schedule(4)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(4))
	}
	// 30 s, 2 min, then 10 min after the last; the refused save's; the scheduled one,
	// which Proton answers, as it does the next; then as at the start.
	want := []int{1, 2, 4, 14, 20, 60, 61, 62, 63, 65}
	for minute := 1; minute <= 66; minute++ {
		mu.Lock()
		before := tries
		answers, reads, refused = minute == 60 || minute == 61, 0, minute == 20
		mu.Unlock()
		a.clk.advance(time.Minute)
		if minute == 20 {
			a.refusedForNow(t)
		} else {
			a.s.next(t, false)
		}
		due := 0
		if slices.Contains(want, minute) {
			due = 1
			a.rests(t)
		} else { // nothing woke the worker
			a.later(t, 0)
		}
		mu.Lock()
		made := tries - before
		mu.Unlock()
		if made != due {
			t.Fatalf("%d tries at minute %d, want %d", made, minute, due)
		}
	}
}
