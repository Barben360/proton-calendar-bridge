package service_test

// The unfinished saves of meetings with guests: what pcb does on its own with
// what a crash, a lost answer or a refused write left in the journal. The
// worker's timer is the test's (inviteWaits and inviteTick), its clock the rig's.

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// restarted serves again with a new service on the same directories and its
// worker of the unfinished saves running; before, when set, runs on it before
// Serve.
func (a *inviteRig) restarted(t *testing.T, before func()) {
	t.Helper()
	a.reopen(t)
	a.svc.UnpacedCalls()
	a.hook(nil, nil)
	a.mu.Lock()
	a.writes = nil
	a.mu.Unlock()
	a.inviteLoop = true
	a.wire()
	if before != nil {
		before()
	}
	a.run(t)
}

// rests waits until the worker has nothing more to do now and returns how long
// it then waits for (0: no save is unfinished).
func (a *inviteRig) rests(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-a.inviteWaits:
		return d
	case <-time.After(waitLimit):
		t.Fatal("the worker of the unfinished saves never came to rest")
		return 0
	}
}

// later moves the clock by d, ends the worker's wait and returns the wait it then
// asks for.
func (a *inviteRig) later(t *testing.T, d time.Duration) time.Duration {
	t.Helper()
	a.clk.advance(d)
	select {
	case a.inviteTick <- time.Time{}:
	case <-time.After(waitLimit):
		t.Fatal("the worker of the unfinished saves does not wait for its timer")
	}
	return a.rests(t)
}

// finish lets the worker run until no save is unfinished, and returns how many
// times it waited.
func (a *inviteRig) finish(t *testing.T) int {
	t.Helper()
	d := a.rests(t)
	for n := range 40 {
		if d == 0 {
			return n
		}
		d = a.later(t, d)
	}
	t.Fatalf("the journal still holds %+v after 40 tries", a.runs(t).Runs)
	return 0
}

// killer kills pcb at one of its steps: a request that changes something at
// Proton, or a write of the journal.
type killer struct {
	mu      sync.Mutex
	steps   []string // so far
	dead    bool
	at      int
	reached bool
	sent    int // the emails out when it died
	files   map[string][]byte
}

// kill makes pcb die at its nth step from now on (from 0; -1: never): before it
// is made or, reached, once a request is done (a write of the journal is done
// when the next step begins). From then on nothing of what it does reaches
// Proton, and buried gives the sealed files back as they were at that moment.
func (a *inviteRig) kill(t *testing.T, nth int, reached bool) *killer {
	t.Helper()
	k := &killer{at: nth, reached: reached, files: map[string][]byte{}}
	die := func() {
		k.dead, k.sent = true, len(a.f.SentMail())
		for _, name := range []string{"invites.sealed", "answers.sealed"} {
			raw, err := os.ReadFile(filepath.Join(a.dirs.State, name))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s when pcb dies: %v", name, err)
			}
			k.files[name] = raw
		}
	}
	a.svc.SetInviteFault(func(log store.InviteLog) error {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.dead {
			return errDisk
		}
		k.steps = append(k.steps, "journal "+journalStage(log))
		if len(k.steps)-1 == k.at && !k.reached {
			die()
			return errDisk
		}
		return nil
	})
	a.tr.set(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		name := ""
		switch {
		case isDraft(req):
			name = "draft"
		case isAttachment(req):
			name = "attachment"
		case isSend(req):
			name = "send"
		case a.isSync(req):
			name = "sync"
		case strings.HasPrefix(req.URL.Path, "/mail/v4/messages/delete"):
			name = "discard"
		default:
			return a.roundTrip(req, send)
		}
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.dead {
			return nil, errReset
		}
		k.steps = append(k.steps, name)
		if len(k.steps)-1 != k.at {
			return a.roundTrip(req, send)
		}
		if k.reached {
			if res, err := a.roundTrip(req, send); err == nil {
				_ = res.Body.Close()
			}
		}
		die()
		return nil, errReset
	})
	return k
}

// buried ends the service that died, and reports whether it did.
func (k *killer) buried(t *testing.T, a *inviteRig) bool {
	t.Helper()
	a.stop(t)
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.dead {
		return false
	}
	for name, raw := range k.files {
		path := filepath.Join(a.dirs.State, name)
		if raw == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return true
}

// told are the emails out: "kind:guests", and "@date" for one occurrence.
func (a *inviteRig) toldOf(t *testing.T) []string {
	t.Helper()
	names := a.emails()
	for i, m := range a.f.SentMail() {
		if rid := line(m.Opened[m.To[0]].ICS, "RECURRENCE-ID"); rid != "" {
			names[i] += "@" + rid
		}
	}
	return names
}

// restartCase is a save that pcb dies in, and what is wanted in the end.
type restartCase struct {
	name   string
	rig    func(*testing.T) *inviteRig
	body   func(*testing.T, *inviteRig) string
	emails []string // all of them, in order
	// written: Proton holds the save, but for the guests whose invitation is one
	// of lost, the emails that did not leave.
	written func(t *testing.T, a *inviteRig, lost []string)
	untold  map[string]string // not told, by the email that did not leave
}

func restartCases() []restartCase {
	at := func(n int64) string { return "@" + stamp(base+n*week) }
	return []restartCase{
		{
			name: "remove C, add D, move",
			rig: func(t *testing.T) *inviteRig {
				return newInviteRig(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
			},
			body: func(t *testing.T, a *inviteRig) string {
				return adding(titled(hourLater(t, dropping(t, a.body(t), cat))), sent(dora))
			},
			emails: []string{"cancel:" + cat, "update:" + bob, "request:" + dora},
			written: func(t *testing.T, a *inviteRig, lost []string) {
				t.Helper()
				guests := []string{bob, dora}
				if slices.Contains(lost, "request:"+dora) {
					guests = guests[:1]
				}
				h := a.wantGuests(t, guests...)
				if h.value("SUMMARY") != "Planning v2" || h.value("DTSTART") != stamp(base+3600) {
					t.Errorf("Proton holds %q at %s, want what the guests were told", h.value("SUMMARY"), h.value("DTSTART"))
				}
			},
			untold: map[string]string{"update:" + bob: bob, "request:" + dora: "+" + dora},
		},
		{
			name:   "a new meeting",
			rig:    func(t *testing.T) *inviteRig { return newInviteRig(t, inviteOptions{seed: withDora}) },
			body:   func(*testing.T, *inviteRig) string { return newMeeting(bob, dora) },
			emails: []string{"request:" + bob + "," + dora},
			written: func(t *testing.T, a *inviteRig, _ []string) {
				t.Helper()
				a.wantGuests(t, bob, dora)
			},
		},
		{
			name: "two dates of a series",
			rig:  func(t *testing.T) *inviteRig { return newSeriesRig(t, []int64{1}, bob) },
			body: func(t *testing.T, a *inviteRig) string {
				return moving(t, moving(t, a.body(t), 2, 7200), 3, 7200)
			},
			emails: []string{"update:" + bob + at(2), "update:" + bob + at(3)},
			written: func(t *testing.T, a *inviteRig, _ []string) {
				t.Helper()
				rows := a.wantDates(t, []int64{1, 2, 3}, bob)
				for _, n := range []int64{2, 3} {
					if got := rows[n].value("DTSTART"); got != stamp(base+n*week+7200) {
						t.Errorf("Proton holds date %d at %s, want the time told", n, got)
					}
				}
			},
			untold: map[string]string{"update:" + bob + at(3): bob},
		},
		{
			name:   "a delete",
			rig:    func(t *testing.T) *inviteRig { return newInviteRig(t, inviteOptions{guests: []string{bob, cat}}) },
			emails: []string{"cancel:" + bob + "," + cat},
			written: func(t *testing.T, a *inviteRig, _ []string) {
				t.Helper()
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want the meeting deleted", len(rows))
				}
			},
		},
	}
}

// start is c's rig, its save ready to be made.
func (c restartCase) start(t *testing.T) (a *inviteRig, save func() int, before []string) {
	t.Helper()
	a = c.rig(t)
	before = raws(a.proton(t, meetUID))
	if c.body == nil {
		return a, func() int { return a.remove(t).Code }, before
	}
	body := c.body(t, a)
	return a, func() int { return a.save(t, body).Code }, before
}

// check is what must hold in the end, whatever died: out are the emails out when
// pcb died first, lost those whose send was recorded and never made.
func (c restartCase) check(t *testing.T, a *inviteRig, before []string, out int, lost []string) {
	t.Helper()
	got := a.toldOf(t)
	var want []string
	if out > 0 {
		want = slices.DeleteFunc(slices.Clone(c.emails), func(e string) bool { return slices.Contains(lost, e) })
	}
	if !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	log := a.runs(t)
	if len(log.Runs) != 0 {
		t.Errorf("the journal still holds %+v", log.Runs)
	}
	var untold []string
	for _, n := range log.NotTold {
		if n.Added {
			n.Email = "+" + n.Email
		}
		untold = append(untold, n.Email)
	}
	if out == 0 {
		if now := raws(a.proton(t, meetUID)); !slices.Equal(now, before) {
			t.Errorf("Proton holds\n%s\nwant it as before the save\n%s", strings.Join(now, "\n"), strings.Join(before, "\n"))
		}
		if len(untold) != 0 {
			t.Errorf("not told %v, want nobody: nothing changed", untold)
		}
	} else {
		c.written(t, a, lost)
		var left []string
		for _, e := range lost {
			left = append(left, c.untold[e])
		}
		if !slices.Equal(untold, left) {
			t.Errorf("not told %v, want %v", untold, left)
		}
	}
	a.wantQuietLog(t)
}

// stepsOf are the steps of c's save when nothing stops it.
func (c restartCase) stepsOf(t *testing.T) []string {
	t.Helper()
	a, save, _ := c.start(t)
	k := a.kill(t, -1, false)
	if code := save(); code >= 300 {
		t.Fatalf("the save answered %d", code)
	}
	if got := a.toldOf(t); !slices.Equal(got, c.emails) {
		t.Fatalf("precondition: sent %v, want %v", got, c.emails)
	}
	k.buried(t, a)
	return k.steps
}

// lostBy is the email never made though its send was recorded when pcb died at
// steps[n], if any.
func (c restartCase) lostBy(steps []string, n int, reached bool) []string {
	if steps[n] != "send" || reached {
		return nil
	}
	i := 0
	for _, s := range steps[:n] {
		if s == "send" {
			i++
		}
	}
	return []string{c.emails[i]}
}

// Wherever pcb dies in a save, at each record of its journal and each call that
// changes something, for each email, the next start finishes or undoes it: nobody
// is emailed twice, Proton holds what guests were told once one was, and is as
// before when none was, a draft included, and the journal ends without a run.
func TestInviteRestartAtEachStep(t *testing.T) {
	t.Parallel()
	for _, c := range restartCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			steps := c.stepsOf(t)
			for n, step := range steps {
				for _, reached := range []bool{false, true} {
					if reached && strings.HasPrefix(step, "journal") {
						continue // the next step, not reached
					}
					t.Run(fmt.Sprintf("%d %s reached %v", n, step, reached), func(t *testing.T) {
						t.Parallel()
						a, save, before := c.start(t)
						k := a.kill(t, n, reached)
						save()
						if !k.buried(t, a) {
							t.Fatalf("precondition: pcb went through %v, and did not die at step %d", k.steps, n)
						}
						a.restarted(t, nil)
						a.finish(t)
						c.check(t, a, before, k.sent, c.lostBy(steps, n, reached))
						if n > 0 && len(a.answerLog(t).Activity) == 0 {
							t.Error("the activity says nothing of the save")
						}
					})
				}
			}
		})
	}
}

// pcb dies again at each step of the recovery itself: the start after that goes
// on all the same.
func TestInviteRestartOfARestart(t *testing.T) {
	t.Parallel()
	// Where the save dies first: nothing out and a draft made, one email out, the
	// send of the second recorded, all out.
	first := map[string][]struct {
		step    string
		nth     int
		reached bool
	}{
		"remove C, add D, move": {{"send", 0, true}, {"send", 1, false}, {"sync", 0, false}},
		"a new meeting":         {{"attachment", 0, true}, {"send", 0, true}},
		"two dates of a series": {{"attachment", 0, false}},
	}
	for _, c := range restartCases() {
		for _, f := range first[c.name] {
			t.Run(fmt.Sprintf("%s/%s %d reached %v", c.name, f.step, f.nth, f.reached), func(t *testing.T) {
				t.Parallel()
				steps := c.stepsOf(t)
				at, seen := -1, 0
				for i, s := range steps {
					if s == f.step {
						if seen == f.nth {
							at = i
							break
						}
						seen++
					}
				}
				if at < 0 {
					t.Fatalf("no such step in %v", steps)
				}
				// died is a rig whose save died there, and whose next start dies at
				// its own nth step.
				died := func(t *testing.T, nth int, reached bool) (a *inviteRig, before []string, out int, k *killer) {
					a, save, before := c.start(t)
					one := a.kill(t, at, f.reached)
					save()
					if !one.buried(t, a) {
						t.Fatal("precondition: pcb did not die in the save")
					}
					a.restarted(t, func() { k = a.kill(t, nth, reached) })
					d := a.rests(t)
					for range 40 {
						k.mu.Lock()
						dead := k.dead
						k.mu.Unlock()
						if d == 0 || dead {
							break
						}
						d = a.later(t, d)
					}
					return a, before, one.sent, k
				}
				a, _, _, k := died(t, -1, false)
				k.buried(t, a)
				if len(k.steps) == 0 {
					t.Fatal("the recovery made no step")
				}
				for n, step := range k.steps {
					for _, reached := range []bool{false, true} {
						if reached && strings.HasPrefix(step, "journal") {
							continue
						}
						t.Run(fmt.Sprintf("%d %s reached %v", n, step, reached), func(t *testing.T) {
							t.Parallel()
							a, before, out, k := died(t, n, reached)
							if !k.buried(t, a) {
								t.Fatalf("precondition: the recovery went through %v, and did not die at step %d", k.steps, n)
							}
							a.restarted(t, nil)
							a.finish(t)
							lost := c.lostBy(steps, at, f.reached)
							if step == "send" && !reached { // recorded by the recovery, and never made
								sends := 0
								for _, s := range k.steps[:n] {
									if s == "send" {
										sends++
									}
								}
								lost = append(lost, c.emails[out+len(lost)+sends])
							}
							c.check(t, a, before, out, lost)
						})
					}
				}
			})
		}
	}
}

// looping is a rig whose worker of the unfinished saves runs, and is at rest.
func looping(t *testing.T, o inviteOptions) *inviteRig {
	t.Helper()
	a := newInviteRig(t, o)
	a.stop(t)
	a.restarted(t, nil)
	if d := a.rests(t); d != 0 {
		t.Fatalf("the worker waits %s with no unfinished save", d)
	}
	return a
}

func syncFails(a *inviteRig, status, code int) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		if a.isSync(req) {
			return protonSays(req, status, code), nil
		}
		return nil, nil
	}
}

// invitesShown is what Health says of the meetings' guests.
func (a *inviteRig) invitesShown(t *testing.T) []service.PendingInvite {
	t.Helper()
	h, err := a.svc.Health(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return h.Invites
}

// wantShown: Health says one thing, this state of these guests.
func (a *inviteRig) wantShown(t *testing.T, state string, guests ...string) service.PendingInvite {
	t.Helper()
	got := a.invitesShown(t)
	if len(got) != 1 || got[0].State != state || !slices.Equal(got[0].Guests, guests) {
		t.Fatalf("Health says %+v, want %s of %v", got, state, guests)
	}
	if got[0].ID == "" || got[0].Title == "" || got[0].Since.IsZero() || strings.Contains(got[0].ID, meetUID) {
		t.Errorf("Health says %+v: it lacks something, or its ID tells the meeting", got[0])
	}
	return got[0]
}

// waited is every wait of the worker from its next rest on, until it waits for
// nothing or n waits were seen.
func (a *inviteRig) waited(t *testing.T, n int) []time.Duration {
	t.Helper()
	var out []time.Duration
	for d := a.rests(t); d != 0; d = a.later(t, d) {
		if out = append(out, d); len(out) == n {
			break
		}
	}
	return out
}

// schedule is n waits: 30 s, 2 min, 10 min, then hourly.
func schedule(n int) []time.Duration {
	out := []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}
	for len(out) < n {
		out = append(out, time.Hour)
	}
	return out[:n]
}

// A write that never lands is given up (ruling R36): at its fourth refusal for
// good, or at its 26th failure of another kind. From then on it holds up no other
// save, and the activity and Health say what the guests know that Proton does not
// hold.
func TestInviteWriteGivenUp(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status, code int
		tries        int
	}{
		"refused for good":     {http.StatusUnprocessableEntity, 2001, service.GiveUpRefusals},
		"a server error":       {http.StatusInternalServerError, 0, service.GiveUpTries},
		"a human verification": {http.StatusUnprocessableEntity, api.CodeHumanVerification, service.GiveUpTries},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
			before := raws(a.proton(t, meetUID))
			body := titled(hourLater(t, a.body(t)))
			a.hook(nil, syncFails(a, tc.status, tc.code))
			wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
			if got, want := a.waited(t, 0), schedule(tc.tries-1); !slices.Equal(got, want) { // the save made the first try
				t.Errorf("the worker waited %d times, %v; want %d, %v", len(got), got, len(want), want)
			}
			log := a.runs(t)
			if len(log.Runs) != 1 || log.Runs[0].GivenUp.IsZero() {
				t.Fatalf("the journal holds %+v, want the run marked as given up", log.Runs)
			}
			a.wantActivity(t, "update-sent "+bob, "invitation-not-recorded", "invitation-not-recorded") // at the first failure, and at the last
			if got := a.lastDetail(t); !strings.Contains(got, "pcb stopped trying") {
				t.Errorf("the activity says %q, want that pcb stopped", got)
			}
			if p := a.wantShown(t, service.StageNotRecorded, bob); p.ID != log.Runs[0].ID {
				t.Errorf("Health's ID is %s, want the run's %s", p.ID, log.Runs[0].ID)
			}
			if now := raws(a.proton(t, meetUID)); !slices.Equal(now, before) {
				t.Error("Proton changed")
			}
			if got := a.emails(); !slices.Equal(got, []string{"update:" + bob}) {
				t.Errorf("sent %v, want the update once", got)
			}

			// The next save lands, is newer than what bob was told, and ends it.
			told := line(last(a.f.SentMail()).Opened[bob].ICS, "SEQUENCE")
			a.hook(nil, nil)
			wantAnswer(t, a.save(t, strings.Replace(a.body(t), "SUMMARY:Planning", "SUMMARY:Planning v3", 1)), http.StatusNoContent, "")
			now := line(last(a.f.SentMail()).Opened[bob].ICS, "SEQUENCE")
			if told == "" || now <= told { // one digit each
				t.Errorf("bob is told SEQUENCE %q after %q, want a higher one", now, told)
			}
			if h := a.held(t); h.value("SUMMARY") != "Planning v3" || h.value("SEQUENCE") != now {
				t.Errorf("Proton holds %q at SEQUENCE %s, want what bob was told last", h.value("SUMMARY"), h.value("SEQUENCE"))
			}
			a.wantSettled(t)
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health still says %+v", got)
			}
			a.wantQuietLog(t)
		})
	}
}

// Tries that did not reach Proton count for nothing, however many: the write is
// made once Proton is back.
func TestInviteOfflineIsNeverGivenUp(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	body := titled(a.body(t))
	// The save's own write fails by the network; its read back too.
	sent := false
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		a.mu.Lock()
		sent = true
		a.mu.Unlock()
		return send()
	}, func(*http.Request) (*http.Response, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if sent {
			return nil, errReset
		}
		return nil, nil
	})
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	n := service.GiveUpTries + 5
	if got := a.waited(t, n); !slices.Equal(got, schedule(n)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(n))
	}
	if r := a.runs(t).Runs; len(r) != 1 || !r[0].GivenUp.IsZero() || r[0].Attempts != 0 {
		t.Fatalf("the journal holds %+v, want the run in progress, no try counted", r)
	}
	a.hook(nil, nil)
	if d := a.later(t, time.Hour); d != 0 {
		t.Errorf("the worker waits %s, want the save finished", d)
	}
	a.wantSettled(t)
	if h := a.wantGuests(t, bob); h.value("SUMMARY") != "Planning v2" {
		t.Errorf("Proton holds %q, want what bob was told", h.value("SUMMARY"))
	}
}

// An email whose outcome cannot be read is given up in the end: Proton is not
// written, and the person is told that the guests may have been told.
func TestInviteOutcomeGivenUp(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, start: base + 30*24*3600})
	before := raws(a.proton(t, meetUID))
	a.hook(answersTo(map[int]sendFunc{0: lost}), func(req *http.Request) (*http.Response, error) {
		if isDraftRead(req) {
			return protonSays(req, http.StatusInternalServerError, 0), nil
		}
		return nil, nil
	})
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusGatewayTimeout, "invitation-outcome-unknown")
	a.wantShown(t, service.StageOutcomeUnknown, bob)
	if got := len(a.waited(t, 0)); got != service.GiveUpTries-1 {
		t.Errorf("the worker waited %d times, want %d", got, service.GiveUpTries-1)
	}
	a.wantActivity(t, "invitation-outcome-unknown "+bob, "invitation-outcome-unknown "+bob)
	if got := a.lastDetail(t); !strings.Contains(got, "pcb stopped trying: the guests may have been told") {
		t.Errorf("the activity says %q", got)
	}
	a.wantShown(t, service.StageOutcomeUnknown, bob)
	if now := raws(a.proton(t, meetUID)); !slices.Equal(now, before) || len(a.emails()) != 1 {
		t.Errorf("Proton changed, or emails %v: want it as before, and one", a.emails())
	}
}

// What was given up ends with the meeting: deleted, over, or no longer to be told
// of (the switch).
func TestInviteGivenUpEnds(t *testing.T) {
	t.Parallel()
	given := func(t *testing.T) *inviteRig {
		a := looping(t, inviteOptions{guests: []string{bob}})
		body := titled(a.body(t))
		a.hook(nil, syncFails(a, http.StatusUnprocessableEntity, 2001))
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		a.waited(t, 0)
		a.hook(nil, nil)
		a.wantShown(t, service.StageNotRecorded, bob)
		return a
	}
	for name, end := range map[string]func(*testing.T, *inviteRig){
		"deleted": func(t *testing.T, a *inviteRig) { wantAnswer(t, a.remove(t), http.StatusNoContent, "") },
		"the switch off": func(t *testing.T, a *inviteRig) {
			setInvites(t, a.env, true, false)
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health says %+v with the switch off, before the journal is cleared", got)
			}
			if err := a.svc.ForgetNotTold(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		"over": func(t *testing.T, a *inviteRig) {
			a.clk.advance(time.Unix(base, 0).Add(48 * time.Hour).Sub(a.clk.Now()))
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health still says %+v of a meeting that is over", got)
			}
			a.record(t, func(*store.InviteLog) {}) // any later save of the account's
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := given(t)
			end(t, a)
			a.wantSettled(t)
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health still says %+v", got)
			}
		})
	}
	t.Run("a refused save leaves it", func(t *testing.T) {
		t.Parallel()
		a := given(t)
		a.hook(answersTo(map[int]sendFunc{0: refused}), nil)
		if rec := a.save(t, titled(a.body(t))); rec.Code < 400 {
			t.Fatalf("precondition: the save = %d", rec.Code)
		}
		a.wantShown(t, service.StageNotRecorded, bob)
	})
}

// The write that failed is made again over an edit made in Proton's web app in
// between: Proton ends with what the guests were told.
func TestInviteRetriedWriteOverWebEdit(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob, cat}})
	body := a.body(t)
	a.hook(nil, a.failingSync(0, false))
	wantAnswer(t, a.save(t, titled(hourLater(t, body))), http.StatusNoContent, "")
	d := a.rests(t)
	a.webGuests(t, strings.Replace(body, "SUMMARY:Planning", "SUMMARY:Mine now", 1))
	if h := a.held(t); h.value("SUMMARY") != "Mine now" {
		t.Fatalf("precondition: Proton holds %q", h.value("SUMMARY"))
	}
	if d = a.later(t, d); d != 0 {
		t.Errorf("the worker waits %s, want the save finished", d)
	}
	if h := a.wantGuests(t, bob, cat); h.value("SUMMARY") != "Planning v2" || h.value("DTSTART") != stamp(base+3600) {
		t.Errorf("Proton holds %q at %s, want what the guests were told", h.value("SUMMARY"), h.value("DTSTART"))
	}
	if got := a.emails(); len(got) != 1 {
		t.Errorf("sent %v, want one email", got)
	}
	a.wantSettled(t)
}

// With the invites switch off, a save no email of which left ends as not sent,
// and one whose first email left is finished, its later emails included. Nobody
// is left as not told.
func TestInviteSwitchOffFinishesWhatLeft(t *testing.T) {
	t.Parallel()
	c := restartCases()[0]
	for name, tc := range map[string]struct {
		nth int
		out int
	}{"nothing left": {0, 0}, "one email left": {1, 1}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _, before := c.start(t)
			a.dies(t, c.body(t, a), tc.nth, isDraft)
			a.stop(t)
			a.record(t, func(l *store.InviteLog) {
				l.NotTold = append(l.NotTold, store.NotTold{CalendarID: a.cal, UID: "another", Title: "T", Email: dan, Since: a.clk.Now()})
			})
			setInvites(t, a.env, true, false)
			a.restarted(t, nil)
			if n := a.finish(t); n != 0 {
				t.Errorf("the worker waited %d times, want all done at once", n)
			}
			c.check(t, a, before, tc.out, nil)
		})
	}
	t.Run("turned off while the save waits for its next try", func(t *testing.T) {
		t.Parallel()
		a := looping(t, inviteOptions{guests: []string{bob}})
		body := titled(a.body(t))
		a.hook(nil, a.failingSync(0, false))
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		a.rests(t)
		setInvites(t, a.env, true, false)
		a.svc.WakeInvites()
		d := a.rests(t)
		if d != 30*time.Second {
			t.Errorf("the worker waits %s, want the save's own wait", d)
		}
		if d = a.later(t, d); d != 0 {
			t.Errorf("the worker waits %s, want the save finished", d)
		}
		a.wantSettled(t)
		if h := a.wantGuests(t, bob); h.value("SUMMARY") != "Planning v2" {
			t.Errorf("Proton holds %q, want what bob was told", h.value("SUMMARY"))
		}
	})
}

// The calendar of an unfinished save is gone: it ends, and the activity says what
// its guests know.
func TestInviteCalendarGone(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		nth  int
		at   func(*http.Request) bool
		kind string
		sent int
	}{
		"nothing left":          {0, isDraft, "invitation-not-sent", 0},
		"nothing left, a draft": {0, isAttachment, "invitation-not-sent", 0},
		"an email left":         {1, isDraft, "invitation-not-recorded", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := restartCases()[0]
			a, _, _ := c.start(t)
			a.dies(t, c.body(t, a), tc.nth, tc.at)
			a.stop(t)
			deletes := a.deletes()
			a.f.RemoveCalendar(a.f.Username, a.cal)
			a.restarted(t, nil)
			a.finish(t)
			a.wantSettled(t)
			activity := a.answerLog(t).Activity
			if len(activity) == 0 || string(activity[len(activity)-1].Kind) != tc.kind ||
				!strings.Contains(activity[len(activity)-1].Detail, "its calendar is no longer in the Proton account") {
				t.Errorf("the activity ends with %+v, want %s because the calendar is gone", activity, tc.kind)
			}
			if got := a.emails(); len(got) != tc.sent {
				t.Errorf("sent %v, want %d", got, tc.sent)
			}
			if got := a.deletes() - deletes; got != map[bool]int{true: 1}[strings.HasSuffix(name, "a draft")] {
				t.Errorf("%d drafts deleted", got)
			}
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health says %+v", got)
			}
			a.wantQuietLog(t)
		})
	}
}

// One guest Proton cannot send to any more, when a save is taken up, is left out
// of the group's email, which goes to the others (ruling R38).
func TestInviteLostGuestLeftOut(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, body string) string
		at     func(*http.Request) bool
		nth    int
		lost   []string
		emails []string
		untold []string
		guests []string
		drafts int // deleted
	}{
		"who stays": {func(_ *testing.T, body string) string { return titled(body) }, isDraft, 1, []string{dan},
			[]string{"cancel:" + cat, "update:" + bob}, []string{dan}, []string{bob, dan}, 0},
		"who stays, a draft made for all": {func(_ *testing.T, body string) string { return titled(body) }, isAttachment, 1, []string{dan},
			[]string{"cancel:" + cat, "update:" + bob}, []string{dan}, []string{bob, dan}, 1},
		"who is added": {func(_ *testing.T, body string) string { return adding(body, sent(dora), sent(dotted)) }, isDraft, 1, []string{dotted},
			[]string{"cancel:" + cat, "request:" + dora}, []string{"+" + dotted}, []string{bob, dan, dora}, 0},
		"everybody": {func(_ *testing.T, body string) string { return titled(body) }, isDraft, 1, []string{bob, dan},
			[]string{"cancel:" + cat}, []string{bob, dan}, []string{bob, dan}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob, cat, dan}})
			a.dies(t, tc.change(t, dropping(t, a.body(t), cat)), tc.nth, tc.at)
			a.stop(t)
			for _, email := range tc.lost {
				a.f.SetUnreachable(email)
			}
			deletes := a.deletes()
			a.restarted(t, nil)
			if n := a.finish(t); n != 0 {
				t.Errorf("the worker waited %d times, want all done at once", n)
			}
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want %v", got, tc.emails)
			}
			if got := a.untold(t); !slices.Equal(got, tc.untold) {
				t.Errorf("not told %v, want %v", got, tc.untold)
			}
			a.wantGuests(t, tc.guests...)
			if got := a.deletes() - deletes; got != tc.drafts {
				t.Errorf("%d drafts deleted, want %d", got, tc.drafts)
			}
			if got := a.lastDetail(t); !strings.Contains(got, "Proton cannot send to them") {
				t.Errorf("the activity says %q, want why", got)
			}
			a.wantSettled(t)
		})
	}
}

// Health shows an unfinished save by what became of its emails, and the guests
// not told by meeting; none of it once settled.
func TestHealthInvites(t *testing.T) {
	t.Parallel()
	t.Run("the outcome unknown, then not told", func(t *testing.T) {
		t.Parallel()
		a := looping(t, inviteOptions{guests: []string{bob, cat}})
		if h, err := a.svc.Health(t.Context()); err != nil || h.Invites != nil {
			t.Fatalf("Health says %+v, %v; want nothing", h.Invites, err)
		}
		body := titled(dropping(t, a.body(t), cat))
		sending := false
		a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
			if !sending { // the first email, the save in progress
				sending = true
				if got := a.invitesShown(t); len(got) != 0 {
					t.Errorf("Health says %+v of a save that goes normally", got)
				}
				return send()
			}
			return nil, errReset
		}, nil)
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		a.hook(nil, nil)
		a.rests(t)
		first := a.wantShown(t, service.StageOutcomeUnknown, bob)
		if d := a.later(t, mail.SendGrace+time.Second); d != 0 {
			t.Fatalf("the worker waits %s, want the outcome known", d)
		}
		told := a.wantShown(t, service.StageNotTold, bob)
		if told.ID == first.ID {
			t.Error("the guest not told has the run's ID")
		}
		a.stop(t)
		a.restarted(t, nil)
		a.rests(t)
		if again := a.wantShown(t, service.StageNotTold, bob); again.ID != told.ID {
			t.Errorf("the ID was %s, and is %s after a restart", told.ID, again.ID)
		}
		wantAnswer(t, a.save(t, strings.Replace(a.body(t), "Planning v2", "Planning v3", 1)), http.StatusNoContent, "")
		if got := a.invitesShown(t); len(got) != 0 {
			t.Errorf("Health still says %+v once bob is told", got)
		}
	})
	t.Run("not recorded", func(t *testing.T) {
		t.Parallel()
		a := looping(t, inviteOptions{guests: []string{bob, cat}})
		body := titled(a.body(t))
		a.hook(nil, a.failingSync(0, false))
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		d := a.rests(t)
		a.wantShown(t, service.StageNotRecorded, bob, cat)
		a.later(t, d)
		if got := a.invitesShown(t); len(got) != 0 {
			t.Errorf("Health still says %+v once Proton is written", got)
		}
	})
	t.Run("one entry per meeting or occurrence, cut", func(t *testing.T) {
		t.Parallel()
		a := looping(t, inviteOptions{guests: []string{bob}})
		rid, now := base, a.clk.Now()
		long := strings.Repeat("x", 5000)
		a.record(t, func(l *store.InviteLog) {
			l.NotTold = []store.NotTold{
				{CalendarID: a.cal, UID: "u", Title: long, Email: long + "@example.org", Since: now},
				{CalendarID: a.cal, UID: "u", Title: long, Email: cat, Since: now.Add(-time.Hour)},
				{CalendarID: a.cal, UID: "u", RecurrenceID: &rid, Title: "One date", Email: cat, Since: now},
				{CalendarID: "c", UID: "u", Title: "Elsewhere", Email: cat, Since: now},
			}
		})
		got := a.invitesShown(t)
		if len(got) != 3 || len(got[0].Guests) != 2 || len(got[1].Guests) != 1 || len(got[2].Guests) != 1 ||
			got[0].ID == got[1].ID || got[1].ID == got[2].ID || got[0].ID == got[2].ID {
			t.Fatalf("Health says %+v, want the meeting, its date and the other calendar's apart", got)
		}
		if !got[0].Since.Equal(now.Add(-time.Hour)) || len(got[0].Title) >= 5000 || len(got[0].Guests[0]) >= 5000 {
			t.Errorf("since %s, title of %d, address of %d: want the oldest, and both cut", got[0].Since, len(got[0].Title), len(got[0].Guests[0]))
		}
	})
}

// invited is missed for dora, whose invitation did not leave: she is not on the
// meeting.
func invited(t *testing.T) *inviteRig {
	t.Helper()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}, seed: withDora})
	a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
	wantAnswer(t, a.save(t, adding(titled(a.body(t)), sent(dora))), http.StatusNoContent, "")
	a.hook(nil, nil)
	if got := a.untold(t); !slices.Equal(got, []string{"+" + dora}) {
		t.Fatalf("precondition: not told %v, want dora not invited", got)
	}
	return a
}

// An edit made in Proton's web app, read by the next pass, settles who is still
// not told (ruling R40), and what the calendar app is served moves with it, ETag
// and sync token together (R41). The pass asks Proton nothing more for it.
func TestNotToldAfterAWebEdit(t *testing.T) {
	t.Parallel()
	unlisted := func(body string) string { return strings.ReplaceAll(body, ";SCHEDULE-STATUS=5.1", "") }
	for name, tc := range map[string]struct {
		rig  func(*testing.T) *inviteRig
		edit func(*testing.T, *inviteRig)
		want []string
	}{
		"nothing": {missed, func(*testing.T, *inviteRig) {}, []string{bob}},
		"another alarm": {missed, func(t *testing.T, a *inviteRig) {
			a.webEdit(t, a.proton(t, meetUID)[0], events.NotificationList{{Type: 1, Trigger: "-PT5M"}})
		}, []string{bob}},
		"another guest": {missed, func(t *testing.T, a *inviteRig) {
			a.webGuests(t, adding(unlisted(a.body(t)), sent(dan)))
		}, []string{bob}},
		"another title": {missed, func(t *testing.T, a *inviteRig) {
			a.webGuests(t, titled(unlisted(a.body(t))))
		}, nil},
		"the guest taken off": {missed, func(t *testing.T, a *inviteRig) {
			a.webGuests(t, adding(dropping(t, unlisted(a.body(t)), bob), sent(dan)))
		}, nil},
		"deleted": {missed, func(t *testing.T, a *inviteRig) { a.f.DeleteEvent(a.cal, a.held(t).id) }, nil},
		"not invited, another title": {invited, func(t *testing.T, a *inviteRig) {
			a.webGuests(t, strings.Replace(unlisted(a.body(t)), "Planning v2", "Planning v3", 1))
		}, []string{"+" + dora}},
		"not invited, invited there": {invited, func(t *testing.T, a *inviteRig) {
			a.webGuests(t, adding(unlisted(a.body(t)), sent(dora)))
		}, nil},
		"not invited, deleted": {invited, func(t *testing.T, a *inviteRig) { a.f.DeleteEvent(a.cal, a.held(t).id) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := tc.rig(t)
			url := service.WithAccountURL(t.Context())
			from, err := a.svc.Changes(url, a.cal, "")
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(t, a)
			reads := 0
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if a.isReadBack(req) {
					a.mu.Lock()
					reads++
					a.mu.Unlock()
				}
				return nil, nil
			})
			a.s.next(t, false)
			if got := a.untold(t); !slices.Equal(got, tc.want) {
				t.Errorf("not told %v, want %v", got, tc.want)
			}
			if reads != 0 {
				t.Errorf("the pass read the meeting %d times more", reads)
			}
			cs, err := a.svc.Changes(url, a.cal, from.Token)
			if err != nil {
				t.Fatal(err)
			}
			if moved := cs.Token != from.Token; moved != (name != "nothing") {
				t.Errorf("the token moved: %v", moved)
			}
			if name == "nothing" || strings.HasSuffix(name, "deleted") {
				return
			}
			rec := a.do(t.Context(), http.MethodGet, a.url(), nil)
			if !slices.ContainsFunc(cs.Changed, func(o service.ObjectInfo) bool { return o.UID == meetUID && o.ETag == rec.Header().Get("ETag") }) {
				t.Errorf("changed %+v, want the meeting under %s", cs.Changed, rec.Header().Get("ETag"))
			}
			if got, want := strings.Contains(rec.Body.String(), "SCHEDULE-STATUS"), slices.Contains(tc.want, bob); got != want {
				t.Errorf("a guest shown as not told: %v, want %v", got, want)
			}
		})
	}
}

// blockedOn holds the first request that is names until release, or until the
// service gives it up.
func (a *inviteRig) blockedOn(is func(*http.Request) bool) (reached <-chan struct{}, release func()) {
	at, open := make(chan struct{}), make(chan struct{})
	var first, once sync.Once
	hold := func(req *http.Request) error {
		var err error
		if is(req) {
			first.Do(func() {
				close(at)
				select {
				case <-open:
				case <-req.Context().Done():
					err = req.Context().Err()
				}
			})
		}
		return err
	}
	a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if err := hold(req); err != nil {
			return nil, err
		}
		return send()
	}, func(req *http.Request) (*http.Response, error) { return nil, hold(req) })
	return at, func() { once.Do(func() { close(open) }) }
}

// A save that arrives while the worker finishes another, of the same meeting or
// not, waits for its end and is then made, on what the other wrote. While the
// worker only sleeps, the meeting's next save is refused for now, and another
// meeting's is made at once.
func TestInviteSaveWhileTheWorkerWorks(t *testing.T) {
	t.Parallel()
	const otherUID = "meeting-2"
	for _, tc := range []struct {
		name, uid, email, title string // title: of the first meeting, in the end
		again                   func(plain string) string
		sleeping, working       int
	}{
		{"the same meeting", meetUID, "update:" + bob, "Planning v3",
			func(plain string) string { return strings.Replace(plain, "SUMMARY:Planning", "SUMMARY:Planning v3", 1) },
			http.StatusServiceUnavailable, http.StatusNoContent},
		{"another", otherUID, "request:" + cat, "Planning v2",
			func(string) string { return strings.ReplaceAll(newMeeting(cat), meetUID, otherUID) },
			http.StatusCreated, http.StatusCreated},
	} {
		start := func(t *testing.T) (a *inviteRig, save func() *httptest.ResponseRecorder, wait time.Duration) {
			a = looping(t, inviteOptions{guests: []string{bob}})
			plain := a.body(t)
			a.hook(nil, a.failingSync(0, false))
			wantAnswer(t, a.save(t, titled(plain)), http.StatusNoContent, "")
			return a, func() *httptest.ResponseRecorder {
				return a.do(t.Context(), http.MethodPut, caldavURL("", answerID, a.cal, service.ObjectName(tc.uid)), []byte(tc.again(plain)))
			}, a.rests(t)
		}
		t.Run(tc.name+", the worker asleep", func(t *testing.T) {
			t.Parallel()
			_, save, _ := start(t)
			rec := save()
			if rec.Code != tc.sleeping {
				t.Fatalf("answered %d %q, want %d", rec.Code, rec.Body, tc.sleeping)
			}
			if rec.Code == http.StatusServiceUnavailable && (rec.Header().Get("Retry-After") != "30" || !strings.Contains(rec.Body.String(), "invitation-in-flight")) {
				t.Errorf("answered %q, Retry-After %q; want in flight, and 30", rec.Body, rec.Header().Get("Retry-After"))
			}
		})
		t.Run(tc.name+", the worker at work", func(t *testing.T) {
			t.Parallel()
			a, save, wait := start(t)
			reached, release := a.blockedOn(a.syncs)
			defer release()
			queued := make(chan struct{})
			var once sync.Once
			a.svc.OnWriteWait(func(string) { once.Do(func() { close(queued) }) })
			a.clk.advance(wait)
			a.inviteTick <- time.Time{}
			await(t, reached, "the worker's write")
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- save() }()
			select {
			case rec := <-done:
				t.Fatalf("answered %d while the worker writes", rec.Code)
			case <-queued: // it waits for the calendar
			case <-time.After(waitLimit):
				t.Fatal("the save neither ended nor waited")
			}
			if got := a.emails(); len(got) != 1 {
				t.Errorf("sent %v while the worker writes, want the first save's alone", got)
			}
			release()
			select {
			case rec := <-done:
				if rec.Code != tc.working {
					t.Errorf("answered %d %q, want %d", rec.Code, rec.Body, tc.working)
				}
			case <-time.After(waitLimit):
				t.Fatal("the save never ended")
			}
			a.wantSettled(t)
			if got, want := a.emails(), []string{"update:" + bob, tc.email}; !slices.Equal(got, want) {
				t.Errorf("sent %v, want %v", got, want)
			}
			if h := a.wantGuests(t, bob); h.value("SUMMARY") != tc.title {
				t.Errorf("Proton holds %q, want %q", h.value("SUMMARY"), tc.title)
			}
			if rows := a.proton(t, tc.uid); len(rows) != 1 {
				t.Errorf("Proton holds %d rows of the meeting saved meanwhile, want 1", len(rows))
			}
		})
	}
}

// Serve does not wait for a save being finished: it stops at its next step, that
// try does not count, and the next start goes on.
func TestInviteWorkerStopsWithServe(t *testing.T) {
	t.Parallel()
	c := restartCases()[0]
	for name, at := range map[string]func(*inviteRig, *http.Request) bool{
		"a draft": onlyReq(isDraft), "a lookup": onlyReq(isLookup), "the write": (*inviteRig).syncs, "the read back": func(a *inviteRig, req *http.Request) bool { return a.isReadBack(req) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _, before := c.start(t)
			a.dies(t, c.body(t, a), 1, isDraft)
			a.stop(t)
			var reached <-chan struct{}
			a.restarted(t, func() {
				reached, _ = a.blockedOn(func(req *http.Request) bool { return at(a, req) })
			})
			await(t, reached, "the worker's request")
			stopped := make(chan struct{})
			go func() { defer close(stopped); a.stop(t) }()
			await(t, stopped, "the end of Serve")
			if r := a.runs(t).Runs; len(r) != 1 || r[0].Attempts != 0 || !r[0].GivenUp.IsZero() {
				t.Fatalf("the journal holds %+v, want the run, no try counted", r)
			}
			a.restarted(t, nil)
			a.finish(t)
			c.check(t, a, before, 1, nil)
		})
	}
}

// An account that never invited anybody has no journal: the worker opens nothing,
// asks Proton nothing and waits for nothing (ruling R43).
func TestInviteWorkerWithoutAJournal(t *testing.T) {
	t.Parallel()
	all := func(a *inviteRig) (n int) {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			n += a.f.Calls(method, "/")
		}
		return n
	}
	for _, on := range []bool{false, true} {
		a := looping(t, inviteOptions{guests: []string{bob}})
		setInvites(t, a.env, true, on)
		calls := all(a)
		a.svc.WakeInvites()
		if d := a.rests(t); d != 0 {
			t.Errorf("the worker waits %s, want for good", d)
		}
		if got := a.invitesShown(t); got != nil {
			t.Errorf("Health says %+v", got)
		}
		if n := all(a) - calls; n != 0 {
			t.Errorf("%d calls to Proton, want none", n)
		}
		names, err := filepath.Glob(filepath.Join(a.dirs.State, "invites*"))
		if err != nil || len(names) != 0 {
			t.Errorf("made %v, %v; want no file", names, err)
		}
	}
}

// A journal that cannot be read stops nothing for good: it is read again an hour
// later, and what it holds is finished.
func TestInviteWorkerJournalUnreadable(t *testing.T) {
	t.Parallel()
	c := restartCases()[0]
	a, _, before := c.start(t)
	a.dies(t, c.body(t, a), 1, isDraft)
	a.stop(t)
	path := filepath.Join(a.dirs.State, "invites.sealed")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not sealed"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.restarted(t, nil)
	if d := a.rests(t); d != time.Hour {
		t.Errorf("the worker waits %s, want an hour", d)
	}
	contains(t, "the log", []byte(a.logs.String()), "the unfinished saves of meetings with guests cannot be read")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if d := a.later(t, time.Hour); d != 0 {
		t.Errorf("the worker waits %s, want the save finished", d)
	}
	c.check(t, a, before, 1, nil)
}

// A write of the journal fails, once or from then on until pcb restarts, at each
// step of the recovery: nobody is emailed twice, and it is finished all the same.
func TestInviteRecoveryJournalFails(t *testing.T) {
	t.Parallel()
	c := restartCases()[0]
	start := func(t *testing.T, fails func(n int) bool) (a *inviteRig, before []string, writes func() int) {
		a, _, before = c.start(t)
		a.dies(t, c.body(t, a), 1, isDraft)
		a.stop(t)
		var mu sync.Mutex
		n := 0
		a.restarted(t, func() {
			a.svc.SetInviteFault(func(store.InviteLog) error {
				mu.Lock()
				defer mu.Unlock()
				n++
				if fails(n - 1) {
					return errDisk
				}
				return nil
			})
		})
		return a, before, func() int { mu.Lock(); defer mu.Unlock(); return n }
	}
	a, _, writes := start(t, func(int) bool { return false })
	a.finish(t)
	total := writes()
	if total < 6 {
		t.Fatalf("precondition: %d writes of the journal, want those of two emails and the end", total)
	}
	for i := range total {
		t.Run(fmt.Sprintf("write %d once", i), func(t *testing.T) {
			t.Parallel()
			a, before, _ := start(t, func(n int) bool { return n == i })
			a.finish(t)
			c.wantAllTold(t, a, before)
		})
		t.Run(fmt.Sprintf("from write %d on", i), func(t *testing.T) {
			t.Parallel()
			a, before, _ := start(t, func(n int) bool { return n >= i })
			for d, n := a.rests(t), 0; d != 0 && n < 3; n++ {
				d = a.later(t, d)
			}
			a.stop(t)
			a.restarted(t, nil)
			a.finish(t)
			c.wantAllTold(t, a, before)
		})
	}
}

// wantAllTold: every email of c left once, or its guests are recorded as not
// told; at least the first did.
func (c restartCase) wantAllTold(t *testing.T, a *inviteRig, before []string) {
	t.Helper()
	got := a.toldOf(t)
	lost := slices.DeleteFunc(slices.Clone(c.emails), func(e string) bool { return slices.Contains(got, e) })
	c.check(t, a, before, 1, lost)
}

// One unfinished save that makes pcb panic holds up no other.
func TestInviteWorkerPanic(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	body := titled(a.body(t))
	a.hook(nil, a.failingSync(0, false))
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	a.stop(t)
	a.record(t, func(l *store.InviteLog) { // first in the journal
		bad := l.Runs[0]
		bad.ID, bad.UID = "bad", "another"
		l.Runs = append([]store.InviteRun{bad}, l.Runs...)
	})
	panics := false
	a.restarted(t, func() {
		a.hook(nil, func(req *http.Request) (*http.Response, error) {
			if a.isReadBack(req) && req.URL.Query().Get("UID") == "another" {
				panics = true
				panic("a bug")
			}
			return nil, nil
		})
	})
	if d := a.rests(t); d == 0 {
		t.Fatal("the worker forgot the save it could not make")
	}
	if !panics {
		t.Fatal("precondition: nothing panicked")
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].ID != "bad" {
		t.Errorf("the journal holds %+v, want the bad one alone", r)
	}
	if h := a.wantGuests(t, bob); h.value("SUMMARY") != "Planning v2" {
		t.Errorf("Proton holds %q, want what bob was told", h.value("SUMMARY"))
	}
}

// Once an email has left, those Proton keeps from leaving do not keep the change
// from it for ever: at the 26th failed try they are given up, their guests are not
// told, and what the first said is written.
func TestInviteLaterEmailsGivenUp(t *testing.T) {
	t.Parallel()
	for name, down := range map[string]func(a *inviteRig) func(*http.Request) (*http.Response, error){
		"no lookups": func(*inviteRig) func(*http.Request) (*http.Response, error) {
			return func(req *http.Request) (*http.Response, error) {
				if isLookup(req) {
					return protonSays(req, http.StatusInternalServerError, 0), nil
				}
				return nil, nil
			}
		},
		"no permission to send": func(a *inviteRig) func(*http.Request) (*http.Response, error) {
			a.f.DenyMail(true)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}, seed: withDora, start: base + 30*24*3600})
			a.dies(t, adding(titled(dropping(t, a.body(t), cat)), sent(dora)), 1, isDraft)
			a.stop(t)
			a.restarted(t, func() { a.hook(nil, down(a)) })
			if got := a.finish(t); got != service.GiveUpTries-1 {
				t.Errorf("the worker waited %d times, want %d", got, service.GiveUpTries-1)
			}
			if got := a.emails(); !slices.Equal(got, []string{"cancel:" + cat}) {
				t.Errorf("sent %v, want the cancellation alone", got)
			}
			if h := a.wantGuests(t, bob); h.value("SUMMARY") != "Planning v2" {
				t.Errorf("Proton holds %q, want the save written", h.value("SUMMARY"))
			}
			if got := a.untold(t); !slices.Equal(got, []string{bob, "+" + dora}) {
				t.Errorf("not told %v, want bob, and dora not invited", got)
			}
			a.wantSettled(t)
		})
	}
}

// The permission to send, or a human verification, may come before that: the
// emails left are then sent.
func TestInviteLaterEmailsOncePermitted(t *testing.T) {
	t.Parallel()
	c := restartCases()[0]
	a, _, before := c.start(t)
	a.dies(t, c.body(t, a), 1, isDraft)
	a.stop(t)
	a.f.DenyMail(true)
	a.restarted(t, nil)
	if got := a.waited(t, 3); !slices.Equal(got, schedule(3)) {
		t.Fatalf("the worker waited %v, want %v", got, schedule(3))
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].Attempts != 3 {
		t.Errorf("the journal holds %+v, want three tries counted", r)
	}
	a.f.DenyMail(false)
	if d := a.later(t, 10*time.Minute); d != 0 {
		t.Errorf("the worker waits %s, want the save finished", d)
	}
	c.check(t, a, before, 1, nil)
}

// Proton holds two rows of one date by the time the write is made again: pcb
// cannot write that, and stops at the fourth try.
func TestInviteTwoRowsOfOneDateGivenUp(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{seed: weekly([]int64{1}, bob)})
	body := moving(t, a.body(t), 1, 7200)
	a.hook(nil, a.failingSync(0, false))
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	weekly([]int64{1}, bob)(a.f, a.cal)                                                          // the series and its date, once more
	if got, want := a.waited(t, 0), schedule(service.GiveUpRefusals); !slices.Equal(got, want) { // the save's own failure was no refusal
		t.Errorf("the worker waited %v, want %v", got, want)
	}
	if r := a.runs(t).Runs; len(r) != 1 || r[0].GivenUp.IsZero() {
		t.Fatalf("the journal holds %+v, want the run marked as given up", r)
	}
	a.wantShown(t, service.StageNotRecorded, bob)
}
