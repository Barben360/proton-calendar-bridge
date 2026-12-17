package service_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

const (
	cutUID   = "second@example.org" // the event of the email the budget cuts
	cutTitle = "Second"
)

// cutAt ends the budget of the reading at each request that at names, which
// gets res, or no answer when it is nil.
func (a *aliasRig) cutAt(at func(*http.Request) bool, res func(*http.Request) *http.Response) {
	var cut atomic.Value
	a.cuts.Store(0)
	a.svc.SetAliasTimer(func(_ time.Duration, c func()) { cut.Store(c) })
	a.hook(nil, func(r *http.Request) (*http.Response, error) {
		if !at(r) {
			return nil, nil
		}
		a.cuts.Add(1)
		if c, ok := cut.Load().(func()); ok {
			c()
		}
		if res != nil {
			return res(r), nil
		}
		return nil, r.Context().Err()
	})
}

// rowsOf names the reads of uid's rows at Proton.
func rowsOf(uid string) func(*http.Request) bool {
	return func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Query().Get("UID") == uid }
}

// warned is the warnings of the log after its first from bytes.
func (a *aliasRig) warned(from int) string {
	var out []string
	for line := range strings.Lines(a.logs.String()[from:]) {
		if strings.Contains(line, "WARN") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "")
}

// pending is the state of the email id, to try again or stopped at.
func (a *aliasRig) pending(t *testing.T, id string) store.AliasRetry {
	t.Helper()
	log := a.aliasLog(t)
	for _, r := range append(log.Retries, log.Stopped) {
		if r.MessageID == id {
			return r
		}
	}
	return store.AliasRetry{}
}

// The budget ended on an email after another one took its time: the email
// did not fail, and the next reading starts with it.
func TestAliasBudgetCutIsNoFailure(t *testing.T) {
	t.Parallel()
	for name, at := range map[string]func(id string) func(*http.Request) bool{
		"while reading":               isRead,
		"while preparing its write":   func(string) func(*http.Request) bool { return rowsOf(cutUID) },
		"while the later ones follow": isRead,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
				a.mail(invite{title: "Kickoff"})
				id = a.mail(invite{uid: cutUID, title: cutTitle})
				if name == "while the later ones follow" {
					a.mail(invite{uid: "third@example.org", title: "Third"})
				}
				a.cutAt(at(id), nil)
			})
			a.wantStarts(t, aliasUID, icsTime(aliasDay))
			a.wantStarts(t, cutUID)
			if r := a.pending(t, id); r.Attempts != 0 || !r.Since.IsZero() || !r.NextTry.IsZero() {
				t.Errorf("a failure is counted: %+v", r)
			}
			if w := a.warned(0); w != "" {
				t.Errorf("the log warns:\n%s", w)
			}
			if since := a.health(t).AliasMailFailingSince; since != nil {
				t.Errorf("failing since %v", since)
			}
			a.hook(nil, nil)
			a.pass(t, time.Minute)
			a.wantStarts(t, cutUID, icsTime(aliasDay))
			want := []string{"Kickoff: Added from your alias", "Second: Added from your alias"}
			if name == "while the later ones follow" {
				want = append(want, "Third: Added from your alias")
			}
			a.wantActivity(t, want...)
		})
	}
}

// The same among the emails to try again: the failures of the one cut stay
// as they were, and it is due at the next pass.
func TestAliasBudgetCutOfARetryIsNoFailure(t *testing.T) {
	t.Parallel()
	for name, at := range map[string]func(id string) func(*http.Request) bool{
		"while reading":             isRead,
		"while preparing its write": func(string) func(*http.Request) bool { return rowsOf(cutUID) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
				a.mail(invite{title: "Kickoff"})
				id = a.mail(invite{uid: cutUID, title: cutTitle})
				a.hook(nil, failing(http.StatusServiceUnavailable, a.isSync))
			})
			before := a.pending(t, id)
			if before.Attempts != 1 {
				t.Fatalf("to try again %+v, want one failure", before)
			}
			a.cutAt(at(id), nil)
			from := len(a.logs.String())
			a.pass(t, 30*time.Second)
			a.wantStarts(t, aliasUID, icsTime(aliasDay))
			if r := a.pending(t, id); r.Attempts != 1 || !r.NextTry.Equal(before.NextTry) {
				t.Errorf("after the cut %+v, want %+v", r, before)
			}
			if w := a.warned(from); w != "" {
				t.Errorf("the log warns:\n%s", w)
			}
			a.hook(nil, nil)
			a.pass(t, time.Second)
			a.wantStarts(t, cutUID, icsTime(aliasDay))
		})
	}
}

// An email cut at the fourth try that would let the later ones go: it is not
// lost.
func TestAliasBudgetCutOfAStoppedEmail(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		id = a.mail(invite{uid: cutUID, title: cutTitle})
		a.hook(nil, failing(http.StatusServiceUnavailable, isRead(id)))
	})
	a.pass(t, time.Minute)
	a.pass(t, 2*time.Minute)
	before := a.pending(t, id)
	if before.Attempts != 3 {
		t.Fatalf("stopped at %+v, want three failures", before)
	}
	since := a.health(t).AliasMailFailingSince
	a.mailAt(invite{title: "Kickoff"}, t0.Add(-time.Hour)) // listed before it
	a.cutAt(isRead(id), nil)
	a.pass(t, 10*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if r := a.aliasLog(t).Stopped; r.MessageID != id || r.Attempts != 3 || !r.NextTry.Equal(before.NextTry) {
		t.Errorf("stopped at %+v, want %+v", r, before)
	}
	if s := a.health(t).AliasMailFailingSince; s == nil || !s.Equal(*since) {
		t.Errorf("failing since %v, want %v", s, since)
	}
	a.hook(nil, nil)
	a.pass(t, time.Minute)
	a.wantStarts(t, cutUID, icsTime(aliasDay))
}

// A whole budget that was not enough for an email is its failure: cut
// again when it is the first of the next reading, it counts and warns.
func TestAliasWholeBudgetNotEnoughIsAFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		at   func(id string) func(*http.Request) bool
		says string
		mail bool // it is the mail that cannot be read
	}{
		"while reading":             {isRead, "a forwarded email could not be read: the later ones wait", true},
		"while preparing its write": {func(string) func(*http.Request) bool { return rowsOf(cutUID) }, "an alias invitation could not be handled", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
				a.mail(invite{title: "Kickoff"})
				id = a.mail(invite{uid: cutUID, title: cutTitle})
				a.cutAt(tc.at(id), nil)
			})
			a.pass(t, time.Minute)
			now := a.clk.Now()
			if r := a.pending(t, id); r.Attempts != 1 || !r.Since.Equal(now) || !r.NextTry.Equal(now.Add(30*time.Second)) {
				t.Errorf("after a whole budget %+v, want one failure at %v", r, now)
			}
			if w := a.warned(0); strings.Count(w, tc.says) != 1 {
				t.Errorf("the log warns:\n%s\nwant once %q", w, tc.says)
			}
			if since := a.health(t).AliasMailFailingSince; tc.mail != (since != nil) {
				t.Errorf("failing since %v, want it set: %t", since, tc.mail)
			}
		})
	}
}

// What Proton answered before the budget ended is a failure, whichever
// email came before.
func TestAliasErrorBeforeTheCutCounts(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		id = a.mail(invite{uid: cutUID, title: cutTitle})
		// Not retried: pcb has the answer when the budget ends.
		a.cutAt(isRead(id), func(r *http.Request) *http.Response { return protonSays(r, http.StatusForbidden, 0) })
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if r := a.pending(t, id); r.Attempts != 1 {
		t.Errorf("the email %+v, want one failure", r)
	}
	if a.health(t).AliasMailFailingSince == nil {
		t.Error("Health does not say that the mail cannot be read")
	}
}

// A write cut once sent may have landed: not confirmed, it counts as before.
func TestAliasBudgetCutOfASentWriteCounts(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		id = a.mail(invite{uid: cutUID, title: cutTitle})
		writes := 0
		a.cutAt(func(r *http.Request) bool {
			if a.isSync(r) {
				writes++
			}
			return a.isSync(r) && writes == 2
		}, nil)
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if r := a.pending(t, id); r.Attempts != 1 || r.NextTry.IsZero() {
		t.Errorf("the email %+v, want one failure", r)
	}
	a.hook(nil, nil)
	a.pass(t, time.Minute)
	a.wantStarts(t, cutUID, icsTime(aliasDay))
}

// Proton refused an email's change, then the budget ended before what it
// holds of the event was read: the refusal stays known, the reading of the
// rest is no failure.
func TestAliasBudgetCutAfterARefusal(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, refuseEntry(2), func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		id = a.mail(invite{uid: cutUID, title: cutTitle})
		writes, calendars := 0, 0
		a.cutAt(func(r *http.Request) bool {
			switch {
			case a.isSync(r):
				writes++
			case writes == 2 && r.Method == http.MethodGet && r.URL.Path == "/calendar/v1":
				calendars++
			}
			return calendars > 0
		}, nil)
	})
	if r := a.pending(t, id); r.Refused == nil || r.Attempts != 0 || !r.NextTry.IsZero() {
		t.Errorf("the email %+v, want it refused, with no failure after", r)
	}
	if w := a.warned(0); strings.Contains(w, "what Proton holds") {
		t.Errorf("the log warns:\n%s", w)
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
	a.hook(nil, nil)
	a.pass(t, time.Second)
	a.wantActivity(t, "Kickoff: Added from your alias", "Second: Ignored: Proton Calendar refused the change")
	if n := a.sendCalls(); n != 2 {
		t.Errorf("%d writes, want the refused one sent once", n)
	}
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("still to try again: %+v", r)
	}
}

// The same for what Proton holds of an event whose email is gone: cut after
// an email, its reading is no failure; with a whole budget, it is one.
func TestAliasBudgetCutOfALeftRecord(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
		id = a.mail(invite{title: "Kickoff"})
	})
	a.cutAt(func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/calendar/v1" }, nil)
	a.f.FailNext(http.MethodGet, "/mail/v4/messages/"+id, http.StatusUnprocessableEntity, 2501, 0)
	from := len(a.logs.String())
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); !ev.Adding() || ev.Tries != 0 || !ev.NextTry.IsZero() {
		t.Errorf("adding %v, tries %d, next %v; want it left as it was", ev.Adding(), ev.Tries, ev.NextTry)
	}
	if w := a.warned(from); w != "" {
		t.Errorf("the log warns:\n%s", w)
	}
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); ev.Tries != 1 || ev.NextTry.IsZero() {
		t.Errorf("tries %d, next %v after a whole budget; want one failure", ev.Tries, ev.NextTry)
	}
}

// The log's lock held by another process as the budget ends is no cut: the
// email, which no save recorded yet, is not lost, though later mail moves the
// position far past it.
func TestAliasLogLockedAtTheCutLosesNoEmail(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mailAt(invite{title: "Kickoff"}, t0.Add(-3*time.Hour))
		id = a.mailAt(invite{uid: cutUID, title: cutTitle}, t0.Add(-2*time.Hour))
		a.f.AddOtherMail(a.f.Username, t0.Add(-time.Hour))
		var cut atomic.Value
		var locked atomic.Bool
		a.svc.SetAliasTimer(func(_ time.Duration, c func()) { cut.Store(c) })
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			if isRead(id)(r) {
				locked.Store(true)
			}
			return nil, nil
		})
		a.svc.SetWriteFault(func(stage string) error {
			if stage == "aliases" && locked.Swap(false) { // the save that queues the email
				cut.Load().(func())()
				return context.DeadlineExceeded
			}
			return nil
		})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, cutUID)
	if r := a.pending(t, id); r.Attempts != 1 {
		t.Errorf("the email %+v, want one failure", r)
	}
	a.hook(nil, nil)
	a.pass(t, time.Minute)
	a.wantStarts(t, cutUID, icsTime(aliasDay))
}

func isListing(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/mail/v4/messages"
}

// A listing that the budget cut after an email was tried did not fail, and
// goes on at the next pass; Health keeps what it said. Cut with nothing
// tried before, it failed.
func TestAliasBudgetCutOfAListing(t *testing.T) {
	t.Parallel()
	const says = "the mailbox could not be listed"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	})
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.pass(t, 30*time.Second) // the second failure: 2 minutes
	a.mail(invite{uid: cutUID, title: cutTitle})
	a.cutAt(isListing, nil)

	from := len(a.logs.String())
	a.pass(t, 30*time.Second) // the listing alone
	since := a.health(t).AliasMailFailingSince
	if since == nil || !since.Equal(a.clk.Now()) || !strings.Contains(a.warned(from), says) {
		t.Fatalf("failing since %v, the log warns:\n%s\nwant a failure of the listing", since, a.warned(from))
	}
	from = len(a.logs.String())
	n := a.listings()
	a.pass(t, 90*time.Second) // after Kickoff's third try
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if w := a.warned(from); w != "" {
		t.Errorf("the log warns:\n%s", w)
	}
	if s := a.health(t).AliasMailFailingSince; s == nil || !s.Equal(*since) {
		t.Errorf("failing since %v, want %v", s, since)
	}
	if a.cuts.Load() != 2 || a.listings() != n {
		t.Fatalf("%d listings cut, %d answered; want the second one cut", a.cuts.Load(), a.listings()-n)
	}
	a.hook(nil, nil)
	a.pass(t, time.Second)
	a.wantStarts(t, cutUID, icsTime(aliasDay))
	if s := a.health(t).AliasMailFailingSince; s != nil {
		t.Errorf("failing since %v once the mailbox was listed", s)
	}
}

// The same for the dates put back.
func TestAliasBudgetCutOfARestore(t *testing.T) {
	t.Parallel()
	const says = "could not be put back"
	var series, date string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, date = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.dropDate(t)
	a.mail(invite{uid: cutUID, title: cutTitle})
	a.cutAt(rowsOf(aliasUID), nil)
	from := len(a.logs.String())
	a.pass(t, time.Minute)
	a.wantStarts(t, cutUID, icsTime(aliasDay))
	a.wantStarts(t, aliasUID, series)
	if ev := a.event(t, aliasUID); a.cuts.Load() != 1 || ev.Tries != 0 || !ev.NextTry.IsZero() {
		t.Errorf("%d cuts, tries %d, next %v; want one cut and no failure", a.cuts.Load(), ev.Tries, ev.NextTry)
	}
	if w := a.warned(from); w != "" {
		t.Errorf("the log warns:\n%s", w)
	}
	a.pass(t, time.Second) // a whole budget
	if ev := a.event(t, aliasUID); ev.Tries != 1 || ev.NextTry.IsZero() {
		t.Errorf("tries %d, next %v after a whole budget; want one failure", ev.Tries, ev.NextTry)
	}
	if w := a.warned(from); strings.Count(w, says) != 1 {
		t.Errorf("the log warns:\n%s\nwant once %q", w, says)
	}
	a.hook(nil, nil)
	a.pass(t, 30*time.Second)
	a.wantStarts(t, aliasUID, series, date)
}

// A refused email that only waited to be settled takes its part of the
// budget too: the email cut after it did not fail.
func TestAliasBudgetCutAfterARefusedRetry(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, refuseEntry(1), func(a *aliasRig) {
		sent := false
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			sent = sent || a.isSync(r)
			if sent && r.Method == http.MethodGet && r.URL.Path == "/calendar/v1" {
				return protonSays(r, http.StatusInternalServerError, 0), nil
			}
			return nil, nil
		})
		a.mail(invite{title: "Kickoff"})
	})
	if r := a.aliasLog(t).Retries; len(r) != 1 || r[0].Refused == nil {
		t.Fatalf("to try again %+v, want the refused email", r)
	}
	id := a.mail(invite{uid: cutUID, title: cutTitle})
	a.cutAt(isRead(id), nil)
	a.pass(t, time.Minute)
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change")
	if r := a.pending(t, id); a.cuts.Load() != 1 || r.Attempts != 0 {
		t.Errorf("%d cuts, the email %+v; want one cut and no failure", a.cuts.Load(), r)
	}
	if a.health(t).AliasMailFailingSince != nil {
		t.Error("Health says that the mail cannot be read")
	}
}

// A cut is never the last try of a refused email: what Proton holds of its
// event is read at the next pass, then it ends.
func TestAliasBudgetCutIsNotTheLastTry(t *testing.T) {
	t.Parallel()
	later := aliasDay.AddDate(0, 1, 0)
	var other, id string
	a := newAliasRig(t, protontest.Options{Write: protontest.WriteOptions{Lab: func(string, bool) protontest.LabAnswer {
		return protontest.LabAnswer{Code: 2001}
	}}}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.mail(invite{title: "Kickoff", start: later})
		id = a.mail(invite{uid: cutUID, title: cutTitle, start: later})
		sent := 0
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			if a.isSync(r) {
				sent++
			}
			uid := r.URL.Query().Get("UID")
			if strings.Contains(r.URL.Path, other+"/events") && (uid == aliasUID && sent > 0 || uid == cutUID && sent > 1) {
				return protonSays(r, http.StatusBadRequest, 0), nil
			}
			return nil, nil
		})
	})
	for _, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 6 * 24 * time.Hour} {
		a.pass(t, wait)
	}
	before := a.pending(t, id)
	if before.Refused == nil || before.Attempts != 6 {
		t.Fatalf("the email %+v, want it refused, with six failures", before)
	}
	a.cutAt(rowsOf(cutUID), nil)
	a.pass(t, 24*time.Hour) // the first email ends; the second one's last try
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change")
	if r := a.pending(t, id); a.cuts.Load() == 0 || r.Refused == nil || r.Attempts != before.Attempts {
		t.Errorf("%d cuts, the email %+v; want it as before %+v", a.cuts.Load(), r, before)
	}
	a.hook(nil, nil)
	a.pass(t, time.Second)
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change", "Second: Ignored: Proton Calendar refused the change")
	if ev := a.aliasLog(t).Events; len(ev) != 0 {
		t.Errorf("records %+v, want none", ev)
	}
}
