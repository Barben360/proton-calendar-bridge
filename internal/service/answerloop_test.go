package service_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// The unfinished answers: what pcb does on its own after a restart, a lost
// send or a failed status write. The worker's timer is the test's (waits and
// tick), its clock the rig's.

// idle waits until the worker has nothing more to do now and returns how
// long it then waits for (0: no answer is unfinished).
func (a *answerRig) idle(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-a.waits:
		return d
	case <-time.After(waitLimit):
		t.Fatal("the worker of the unfinished answers never came to rest")
		return 0
	}
}

// untilIdle is idle until the worker waits for want.
func (a *answerRig) untilIdle(t *testing.T, want time.Duration) {
	t.Helper()
	for a.idle(t) != want {
	}
}

// after moves the clock by d, ends the worker's wait and returns the wait it
// then asks for.
func (a *answerRig) after(t *testing.T, d time.Duration) time.Duration {
	t.Helper()
	a.clk.advance(d)
	select {
	case a.tick <- time.Time{}:
	case <-time.After(waitLimit):
		t.Fatal("the worker of the unfinished answers does not wait for its timer")
	}
	return a.idle(t)
}

// status is the account's status on the row id, as Proton holds it.
func (a *answerRig) status(t *testing.T, id string) int {
	t.Helper()
	for _, row := range a.proton(t, a.uid) {
		var f struct {
			Attendees []struct {
				ID, Token string
				Status    int
			}
		}
		if err := json.Unmarshal(row.Raw, &f); err != nil {
			t.Fatal(err)
		}
		for _, at := range f.Attendees {
			if row.ID == id && at.Token == a.token {
				return at.Status
			}
		}
	}
	t.Fatalf("no row %s with the account on it", id)
	return 0
}

// elsewhere answers the row id in Proton's web app.
func (a *answerRig) elsewhere(t *testing.T, id string, status int) {
	t.Helper()
	a.clk.advance(time.Second)
	for _, row := range a.proton(t, invUID) {
		var f struct{ Attendees []struct{ ID, Token string } }
		if err := json.Unmarshal(row.Raw, &f); err != nil {
			t.Fatal(err)
		}
		for _, at := range f.Attendees {
			if row.ID == id && at.Token == "tokme" {
				if err := events.PutAttendeeStatus(t.Context(), a.pc, a.cal, id, at.ID, status, a.clk.Now().Unix()); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
	}
	t.Fatalf("no row %s with the account on it", id)
}

// draft is the state of the draft id, read by the web app (a login of its
// own: the rig's pc reads calendars only).
func (a *answerRig) draft(t *testing.T, id string) mail.State {
	t.Helper()
	c := api.New(a.f.Login(t, a.f.Username), api.Options{BaseURL: a.f.URL})
	st, err := mail.DraftState(t.Context(), c, id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (a *answerRig) deletes() int { return a.f.Calls(http.MethodPut, "/mail/v4/messages/delete") }

// lastDetail is the detail of the newest activity entry.
func (a *answerRig) lastDetail(t *testing.T) string {
	t.Helper()
	log := a.answerLog(t)
	if len(log.Activity) == 0 {
		t.Fatal("no activity")
	}
	return log.Activity[len(log.Activity)-1].Detail
}

// failing answers the requests pick names with status, whatever Proton says.
func failing(status int, pick func(*http.Request) bool) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		if pick(req) {
			return protonSays(req, status, 0), nil
		}
		return nil, nil
	}
}

func isStatus(req *http.Request) bool {
	return req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/attendees/")
}

// isRecord reports whether req writes an answer's status: the attendee's of
// a direct invitation, the rows again for an alias's.
func isRecord(req *http.Request) bool {
	return isStatus(req) || req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/events/sync")
}

func isPersonal(req *http.Request) bool {
	return req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/personal")
}

func isUpgrade(req *http.Request) bool {
	return req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/upgrade")
}

func isNewDraft(req *http.Request) bool {
	return req.Method == http.MethodPost && req.URL.Path == "/mail/v4/messages"
}

func isUpload(req *http.Request) bool {
	return req.Method == http.MethodPost && req.URL.Path == "/mail/v4/attachments"
}

func isDraftRead(req *http.Request) bool {
	id, ok := strings.CutPrefix(req.URL.Path, "/mail/v4/messages/")
	return ok && req.Method == http.MethodGet && !strings.Contains(id, "/")
}

// pendingStatus accepts the invitation by PUT body (nil: as served) while
// Proton fails the status writes: the email left, the status waits. It
// returns once the worker waits for the first try.
func (a *answerRig) pendingStatus(t *testing.T, body []byte) {
	t.Helper()
	if body == nil {
		body = partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	}
	a.hook(nil, failing(http.StatusServiceUnavailable, isStatus))
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
}

// stop ends the rig's Serve and closes its service.
func (a *answerRig) stop(t *testing.T) {
	t.Helper()
	a.s.cancel()
	err := <-a.s.done
	a.s.done <- err // for the rig's cleanup
	if err := a.svc.Close(); err != nil {
		t.Fatal(err)
	}
}

// restart serves again with a new service on the same directories, its
// requests going through and its log of writes empty.
func (a *answerRig) restart(t *testing.T) {
	t.Helper()
	a.reopen(t)
	a.hook(nil, nil)
	a.mu.Lock()
	a.writes = nil
	a.mu.Unlock()
	a.wire()
	a.run(t)
}

// killedAt accepts the invitation and kills pcb at the first request at
// picks: it reaches Proton or not, no later one does, and answers.sealed
// stays as it was at that moment. It returns the intent left.
func (a *answerRig) killedAt(t *testing.T, reached bool, at func(*http.Request) bool) store.AnswerIntent {
	t.Helper()
	return a.killedOn(t, a.accepted(t), reached, at)
}

// killedOn is killedAt for the answer in the PUT body.
func (a *answerRig) killedOn(t *testing.T, body []byte, reached bool, at func(*http.Request) bool) store.AnswerIntent {
	t.Helper()
	var (
		mu   sync.Mutex
		dead bool
		left []byte
	)
	a.tr.set(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case dead:
		case !at(req):
			return a.roundTrip(req, send)
		default:
			dead = true
			var err error
			if left, err = os.ReadFile(a.answers().Path); err != nil {
				t.Errorf("answers.sealed when killed: %v", err)
			}
			if reached {
				if res, err := send(); err == nil {
					_ = res.Body.Close()
				}
			}
		}
		return nil, errReset
	})
	a.putDAV(t, body)
	a.stop(t)
	if !dead {
		t.Fatal("precondition: the request to die at was never made")
	}
	if err := os.WriteFile(a.answers().Path, left, 0o600); err != nil {
		t.Fatal(err)
	}
	log := a.answerLog(t)
	if len(log.Intents) != 1 {
		t.Fatalf("intents %+v when killed, want one", log.Intents)
	}
	return log.Intents[0]
}

// Review Focus 1: the send times out and leaves later. The client is told
// 504; 30 s later pcb finds the email sent, records the status, and sends
// nothing again, then or when the client repeats its PUT.
func TestAnswerTimedOutSendCompletesLater(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.svc.SetAnswerSendBudget(3 * time.Second)
	var hold *protontest.Hold
	a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		hold = a.f.HoldNextLost(http.MethodPost, req.URL.Path)
		return send()
	}, nil)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	wantAnswer(t, a.putDAV(t, body), http.StatusGatewayTimeout, "reply-outcome-unknown")
	a.wantNothingRecorded(t)
	a.untilIdle(t, 30*time.Second)

	hold.Release()
	await(t, hold.Done(), "the late send")
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("the worker waits %v more, want nothing left", d)
	}
	if st := a.status(t, id); st != events.StatusAccepted {
		t.Errorf("status %d, want accepted", st)
	}
	a.wantLog(t, "", store.ActivityReplyOutcomeUnknown, store.ActivityReplySent, store.ActivityStatusRecorded)
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "ACCEPTED", "ACCEPTED")), http.StatusNoContent, "")
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 || !slices.Equal(a.statuses(), []int{3}) {
		t.Errorf("%d emails, statuses %v; want one of each", n, a.statuses())
	}
}

// pcb dies at each step of an answer, and the next start takes it from
// there: at most one email in all, never one for a draft that reads sent. An
// invitation from an alias goes through the same steps, but for the upgrade,
// on its own route.
func TestRestartResumesEachStep(t *testing.T) {
	t.Parallel()
	type invited struct {
		name     string
		rig      func(t *testing.T) (a *answerRig, restart func(*testing.T))
		from, to string
		record   string               // how the status is written
		before   []store.ActivityKind // of the event itself
	}
	direct := invited{"direct", func(t *testing.T) (*answerRig, func(*testing.T)) {
		a := newAnswerRig(t, seedInvitation(nil, autoAdded))
		return a, a.restart
	}, answerMe, answerBoss, "attendees", nil}
	alias := invited{"alias", func(t *testing.T) (*answerRig, func(*testing.T)) {
		a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
		return a.answerRig, a.restart
	}, answerMe, aliasReverse, "sync", []store.ActivityKind{store.ActivityAliasAdded}}
	resumed := []store.ActivityKind{store.ActivityReplySent, store.ActivityStatusRecorded}
	for _, tc := range []struct {
		name    string
		at      func(*http.Request) bool
		reached bool
		step    store.AnswerStep
		emails  int
		status  int
		writes  []string // after the restart
		left    store.AnswerStep
		log     []store.ActivityKind
	}{
		{"prepared", isUpgrade, false, store.StepPrepared, 1, 3, []string{"upgrade", "send", "record"}, "", resumed},
		{"prepared, the upgrade applied", isUpgrade, true, store.StepPrepared, 1, 3, []string{"send", "record"}, "", resumed},
		{"upgraded", isNewDraft, false, store.StepUpgraded, 1, 3, []string{"send", "record"}, "", resumed},
		{"upgraded, a draft made", isNewDraft, true, store.StepUpgraded, 1, 3, []string{"send", "record"}, "", resumed},
		{"drafted", isUpload, false, store.StepDrafted, 1, 3, []string{"send", "record"}, "", resumed},
		{"drafted, its ICS uploaded", isUpload, true, store.StepDrafted, 1, 3, []string{"send", "record"}, "", resumed},
		{"sending, sent", isSend, true, store.StepSending, 1, 3, []string{"record"}, "", resumed},
		{"sending, not sent", isSend, false, store.StepSending, 0, 0, nil, store.StepSending, nil},
		{"sent", isRecord, false, store.StepSent, 1, 3, []string{"record"}, "", resumed},
		{"sent, the status applied", isRecord, true, store.StepSent, 1, 3, nil, "", resumed},
	} {
		for _, inv := range []invited{direct, alias} {
			step := tc.step
			switch {
			case inv.record != "sync":
			case tc.step == store.StepPrepared:
				continue // an alias's row is never upgraded
			case tc.step == store.StepUpgraded:
				step = store.StepPrepared
			}
			t.Run(inv.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				a, restart := inv.rig(t)
				id := a.proton(t, a.uid)[0].ID
				in := a.killedAt(t, tc.reached, tc.at)
				if in.Step != step {
					t.Fatalf("precondition: killed at %s, want %s", in.Step, step)
				}
				restart(t)
				wait := a.idle(t)
				sent := a.f.SentMail()
				if len(sent) != tc.emails {
					t.Fatalf("%d emails, want %d", len(sent), tc.emails)
				}
				if len(sent) == 1 && (sent[0].From != inv.from || !slices.Equal(sent[0].To, []string{inv.to})) {
					t.Errorf("sent from %s to %v, want from %s to %s", sent[0].From, sent[0].To, inv.from, inv.to)
				}
				if in.DraftID != "" && len(sent) == 1 && sent[0].DraftID != in.DraftID {
					t.Error("the email left from another draft than the one recorded")
				}
				writes := slices.Clone(tc.writes)
				for i, w := range writes {
					if w == "record" {
						writes[i] = inv.record
					}
				}
				if o := a.order(); !slices.Equal(o, writes) {
					t.Errorf("writes after the restart %v, want %v", o, writes)
				}
				if st := a.status(t, id); st != tc.status {
					t.Errorf("status %d, want %d", st, tc.status)
				}
				got := a.wantLog(t, tc.left, slices.Concat(inv.before, tc.log)...)
				if tc.left == "" {
					if wait != 0 {
						t.Errorf("the worker waits %v, want nothing left", wait)
					}
					contains(t, "the next GET", a.get(t), a.line("ACCEPTED"))
					return
				}
				if wait != 2*time.Minute || got.Attempts != 1 || !got.NextTry.Equal(a.clk.Now().Add(wait)) {
					t.Errorf("waits %v, intent %+v; want its second try in 2 min", wait, got)
				}
				if a.draft(t, in.DraftID) != mail.StateDraft || a.deletes() != 0 {
					t.Error("the draft of a send that may yet leave was touched")
				}
			})
		}
	}
}

// A status Proton keeps refusing is tried again after 30 s, 2 min, 10 min,
// then every hour, never before, and the activity names it once.
func TestBackoffSchedule(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.pendingStatus(t, nil)
	tries := func() int { return len(a.order()) - 2 } // the send and the answer's own try aside
	waits := []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour, time.Hour}
	for i, w := range waits[:5] {
		if d := a.after(t, w-time.Second); tries() != i || d != time.Second {
			t.Fatalf("%d tries a second before the %dth is due, waits %v; want %d and 1 s", tries(), i+1, d, i)
		}
		if d := a.after(t, time.Second); tries() != i+1 || d != waits[i+1] {
			t.Fatalf("%d tries once the %dth is due, then waits %v; want %d and %v", tries(), i+1, d, i+1, waits[i+1])
		}
	}
	if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); in.Attempts != 5 {
		t.Errorf("%d attempts recorded, want 5", in.Attempts)
	}
	a.hook(nil, nil)
	if d := a.after(t, time.Hour); d != 0 {
		t.Errorf("waits %v once recorded, want nothing left", d)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
	if n := len(a.f.SentMail()); n != 1 || !slices.Equal(a.statuses(), []int{3}) {
		t.Errorf("%d emails, statuses %v; want one, accepted", n, a.statuses())
	}
}

// What ends an answer whose email left and whose status waits: the status is
// not written, and the activity says why.
func testRetryDropped(t *testing.T, reason string, change func(t *testing.T, a *answerRig, id string)) (*answerRig, string) {
	t.Helper()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.pendingStatus(t, nil)
	change(t, a, id)
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if o := a.order(); !slices.Equal(o, []string{"send", "attendees"}) {
		t.Errorf("writes %v, want none after the answer's own", o)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityAnswerDropped)
	if got := a.lastDetail(t); !strings.Contains(got, reason) || !strings.Contains(got, "the reply had left") {
		t.Errorf("dropped as %q, want %q and that the reply had left", got, reason)
	}
	return a, id
}

// Review Focus 3: the organizer changed the event while the status waited.
// The answer was to the older version: it is not written on the new one.
func TestRetryDroppedWhenOrganizerUpdates(t *testing.T) {
	t.Parallel()
	testRetryDropped(t, "the organizer changed the event", func(t *testing.T, a *answerRig, id string) {
		e := invitation()
		e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1)
		a.f.UpdateEvent(a.cal, id, e)
		a.wantNothingRecorded(t)
	})
}

func TestRetryDroppedWhenEventEnds(t *testing.T) {
	t.Parallel()
	testRetryDropped(t, "the event has ended", func(_ *testing.T, a *answerRig, _ string) {
		a.clk.advance(time.Unix(base+3600, 0).Sub(a.clk.Now()) - 30*time.Second)
	})
}

func TestRetryDroppedWhenRowGone(t *testing.T) {
	t.Parallel()
	testRetryDropped(t, "the invitation is gone", func(_ *testing.T, a *answerRig, id string) {
		a.f.DeleteEvent(a.cal, id)
	})
}

// The whole calendar is gone, as a sync pass found.
func TestRetryDroppedWhenCalendarGone(t *testing.T) {
	t.Parallel()
	testRetryDropped(t, "the invitation is gone", func(t *testing.T, a *answerRig, _ string) {
		a.f.RemoveCalendar(a.f.Username, a.cal)
		a.s.next(t, false)
	})
}

// The organizer took the account off the event without a new SEQUENCE.
func TestRetryDroppedWhenNoLongerInvited(t *testing.T) {
	t.Parallel()
	testRetryDropped(t, "no longer invited", func(_ *testing.T, a *answerRig, id string) {
		e := invitation()
		e.Card = strings.Replace(e.Card, "\r\n"+meAttendee("NEEDS-ACTION"), "", 1)
		a.f.UpdateEvent(a.cal, id, e)
	})
}

// A newer answer given in Proton's web app is never overwritten.
func TestRetryDroppedWhenAnsweredElsewhere(t *testing.T) {
	t.Parallel()
	a, id := testRetryDropped(t, "answered elsewhere", func(t *testing.T, a *answerRig, id string) {
		a.elsewhere(t, id, events.StatusDeclined)
	})
	if st := a.status(t, id); st != events.StatusDeclined {
		t.Errorf("status %d, want the web app's declined", st)
	}
}

// What an answer dropped before its email is known to have left does with
// its draft, and what it tells: deleted while nothing can have left, kept
// within the grace of a send, deleted past it.
func TestDroppedAnswerAndItsDraft(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		at      func(*http.Request) bool
		reached bool
		wait    time.Duration // before the restart
		draft   mail.State    // 0: none was made
		says    string
	}{
		{"prepared", isUpgrade, false, 0, 0, "no reply was sent"},
		{"drafted", isUpload, false, 0, mail.StateGone, "no reply was sent"},
		{"sending, within the grace", isSend, false, 0, mail.StateDraft, "the reply may have left"},
		{"sending, past the grace", isSend, false, mail.SendGrace, mail.StateGone, "no reply was sent"},
		{"sending, sent", isSend, true, 0, mail.StateSent, "the reply had left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id, autoAdded))
			in := a.killedAt(t, tc.reached, tc.at)
			emails := len(a.f.SentMail())
			e := invitation()
			e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1)
			a.f.UpdateEvent(a.cal, id, e)
			a.clk.advance(tc.wait)
			a.restart(t)
			if d := a.idle(t); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			a.wantLog(t, "", store.ActivityAnswerDropped)
			if got := a.lastDetail(t); !strings.Contains(got, "the organizer changed the event") || !strings.Contains(got, tc.says) {
				t.Errorf("dropped as %q, want the organizer's change and %q", got, tc.says)
			}
			if tc.draft != 0 && a.draft(t, in.DraftID) != tc.draft {
				t.Errorf("the draft reads %v, want %v", a.draft(t, in.DraftID), tc.draft)
			}
			if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != emails {
				t.Errorf("writes %v, %d emails; want none more", o, len(a.f.SentMail()))
			}
		})
	}
}

// A read that fails says nothing about the event: the answer waits, at any
// step, even when the event is in fact gone.
func TestFailedReadNeverDrops(t *testing.T) {
	t.Parallel()
	for _, step := range []struct {
		name string
		at   func(*http.Request) bool
		step store.AnswerStep
	}{{"prepared", isUpgrade, store.StepPrepared}, {"drafted", isUpload, store.StepDrafted}, {"sending", isSend, store.StepSending}, {"sent", isStatus, store.StepSent}} {
		for _, why := range []string{"offline", "5xx", "refused"} {
			t.Run(step.name+", "+why, func(t *testing.T) {
				t.Parallel()
				var id string
				a := newAnswerRig(t, seedInvitation(&id, autoAdded))
				a.killedAt(t, false, step.at)
				a.f.DeleteEvent(a.cal, id)
				a.reopen(t)
				a.wire()
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					switch {
					case !a.isReadBack(req):
						return nil, nil
					case why == "offline":
						return nil, errReset
					case why == "5xx":
						return protonSays(req, http.StatusBadGateway, 0), nil
					}
					return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
				})
				a.run(t)
				if d := a.idle(t); d != 2*time.Minute {
					t.Errorf("waits %v, want 2 min", d)
				}
				var log []store.ActivityKind
				if step.step == store.StepSent {
					log = append(log, store.ActivityReplySent)
				}
				if in := a.wantLog(t, step.step, log...); in.Attempts != 1 {
					t.Errorf("%d attempts, want 1", in.Attempts)
				}
				if a.deletes() != 0 {
					t.Error("a draft was deleted")
				}
				a.hook(nil, nil) // Proton shows it gone
				if d := a.after(t, 2*time.Minute); d != 0 {
					t.Errorf("waits %v, want nothing left", d)
				}
				a.wantLog(t, "", append(log, store.ActivityAnswerDropped)...)
			})
		}
	}
}

// The account is signed out by Proton while a status waits: nothing is
// dropped.
func TestSignedOutNeverDrops(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.pendingStatus(t, nil)
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		return protonSays(req, http.StatusUnauthorized, 401), nil
	})
	a.after(t, 30*time.Second)
	if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); in.Sequence != 1 {
		t.Errorf("intent %+v", in)
	}
	// Serve may have seen the ended session by itself before this stop.
	a.s.cancel()
	if err := <-a.s.done; err != nil {
		if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != "the Proton session has ended" {
			t.Errorf("Serve = %v, want nil or the ended session", err)
		}
	}
	a.s.done <- nil // for the rig's cleanup
}

// A state.json that cannot be read is not a switch turned off.
func TestUnreadableStateNeverDrops(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.pendingStatus(t, nil)
	path := filepath.Join(a.dirs.State, "state.json")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 30*time.Second {
		t.Errorf("waits %v, want 30 s: nothing could be recorded, and it must not spin", d)
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
}

// A draft that cannot be read when the answer resumes is neither sent nor
// given up: the next try sends it, once.
func TestResumeDraftUnreadableBacksOff(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	in := a.killedAt(t, false, isUpload)
	a.reopen(t)
	a.wire()
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isDraftRead(req) {
			return protonSays(req, http.StatusForbidden, 9101), nil
		}
		return nil, nil
	})
	a.run(t)
	if d := a.idle(t); d != 2*time.Minute {
		t.Errorf("waits %v, want 2 min", d)
	}
	a.wantLog(t, store.StepDrafted)
	if st := a.draft(t, in.DraftID); st != mail.StateDraft {
		t.Fatalf("the draft reads %v, want it kept", st)
	}
	a.hook(nil, nil)
	if d := a.after(t, 2*time.Minute); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if sent := a.f.SentMail(); len(sent) != 1 || sent[0].DraftID != in.DraftID {
		t.Errorf("sent %+v, want the draft once", sent)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusRecorded)
}

// What fails before the email leaves waits too, while nothing says it can
// never work; then one email leaves.
func TestResumeBeforeTheEmailBacksOff(t *testing.T) {
	t.Parallel()
	for name, pick := range map[string]func(*http.Request) bool{"the organizer's keys": isLookup, "the upgrade": isUpgrade} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil, autoAdded))
			a.killedAt(t, false, isUpgrade)
			a.reopen(t)
			a.wire()
			a.hook(nil, failing(http.StatusServiceUnavailable, pick))
			a.run(t)
			if d := a.idle(t); d != 2*time.Minute {
				t.Errorf("waits %v, want 2 min", d)
			}
			if log := a.answerLog(t); len(log.Intents) != 1 || len(log.Activity) != 0 {
				t.Fatalf("log %+v, want the intent alone", log)
			}
			a.hook(nil, nil)
			if d := a.after(t, 2*time.Minute); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			if n := len(a.f.SentMail()); n != 1 || len(a.f.AttendeeCalls()) != 1 {
				t.Errorf("%d emails, want 1", n)
			}
		})
	}
}

// The upgrade or the send that Proton refuses for good ends the answer as a
// PUT's would: reply not sent, nothing recorded.
func TestResumeRefusedForGood(t *testing.T) {
	t.Parallel()
	for name, pick := range map[string]func(*http.Request) bool{"the upgrade": isUpgrade, "the send": isSend} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil, autoAdded))
			a.killedAt(t, false, isUpgrade)
			a.reopen(t)
			a.wire()
			refuse := failing(http.StatusUnprocessableEntity, pick)
			a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				if res, _ := refuse(req); res != nil {
					return res, nil
				}
				return send()
			}, refuse)
			a.run(t)
			if d := a.idle(t); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			a.wantNothingRecorded(t)
			a.wantLog(t, "", store.ActivityReplyNotSent)
		})
	}
}

// The same answer was given in Proton's web app, which told the organizer:
// pcb sends no second email, deletes its draft and finishes.
func TestResumeSameAnswerGivenElsewhereSendsNothing(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	in := a.killedAt(t, false, isUpload)
	a.elsewhere(t, id, events.StatusAccepted)
	a.restart(t)
	if d := a.idle(t); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Errorf("writes %v, %d emails; want none", o, len(a.f.SentMail()))
	}
	if st := a.draft(t, in.DraftID); st != mail.StateGone {
		t.Errorf("the draft reads %v, want it deleted", st)
	}
	a.wantLog(t, "", store.ActivityStatusRecorded)
}

// The invited address's key is no longer unlocked: pcb cannot sign for it,
// so nothing is sent and the answer ends.
func TestResumeFromAKeylessAddressIsDropped(t *testing.T) {
	t.Parallel()
	const alias = "alias@proton.local"
	var id string
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddKeylessAddress(f.Username, alias)
		e := invitation()
		e.Card = strings.ReplaceAll(e.Card, answerMe, alias)
		id = f.AddEvent(cal, e)
	})
	a.untilIdle(t, 0)
	in := store.AnswerIntent{ID: "earlier", CalendarID: a.cal, EventID: id, UID: invUID, Answer: "accepted", Sequence: 1,
		From: alias, To: answerBoss, Title: "Board review", Step: store.StepPrepared, Created: a.clk.Now(), NextTry: a.clk.Now()}
	if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { log.Intents = append(log.Intents, in); return nil }); err != nil {
		t.Fatal(err)
	}
	if d := a.after(t, 0); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if o := a.order(); len(o) != 0 || a.f.Calls(http.MethodPost, "/mail/v4/messages") != 0 {
		t.Errorf("writes %v, want none and no draft", o)
	}
	a.wantLog(t, "", store.ActivityAnswerDropped)
	if got := a.lastDetail(t); !strings.Contains(got, "key is not unlocked") {
		t.Errorf("dropped as %q", got)
	}
}

// A send that never completes: while Proton may still send it (15 minutes)
// the draft stays; from then on it is deleted and the answer ends, unsent.
func TestResolveNotSentAfterGrace(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	in := a.killedAt(t, false, isSend)
	a.restart(t)
	if d := a.idle(t); d != 2*time.Minute { // the try at the start
		t.Fatalf("waits %v, want 2 min", d)
	}
	for _, w := range []time.Duration{2 * time.Minute, 10 * time.Minute} {
		if d := a.after(t, w); d == 0 || a.deletes() != 0 || a.draft(t, in.DraftID) != mail.StateDraft {
			t.Fatalf("waits %v, %d deletes within the grace; want the draft kept", d, a.deletes())
		}
	}
	a.wantLog(t, store.StepSending)
	if d := a.after(t, time.Hour); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if a.deletes() != 1 || a.draft(t, in.DraftID) != mail.StateGone {
		t.Errorf("%d deletes, the draft reads %v; want it deleted", a.deletes(), a.draft(t, in.DraftID))
	}
	a.wantNothingRecorded(t)
	if n := len(a.f.SentMail()); n != 0 || len(a.order()) != 0 {
		t.Errorf("%d emails, writes %v; want none", n, a.order())
	}
	a.wantLog(t, "", store.ActivityReplyNotSent)
}

// An intent outlives its own success, its removal having failed, and the
// person then answers in Proton's web app: with another answer, or back to
// the one before pcb's. Neither is overwritten.
func TestRecordedAnswerLeftBehindOverwritesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		webApp  int
		process string
	}{
		{"another answer, after a restart", events.StatusTentative, "restarted"},
		{"another answer", events.StatusTentative, "same"},
		{"the answer before pcb's", events.StatusAccepted, "same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id, func(e *protontest.Event) {
				e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), meAttendee("ACCEPTED"), 1)
			}))
			path := a.answers().Path
			var left []byte
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				switch {
				case isStatus(req):
					var err error
					if left, err = os.ReadFile(path); err != nil {
						t.Errorf("answers.sealed: %v", err)
					}
				case left != nil && a.isReadBack(req): // the removal that follows fails
					if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
						t.Error(err)
					}
				}
				return nil, nil
			})
			wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "ACCEPTED", "DECLINED")), http.StatusNoContent, "")
			if st := a.status(t, id); st != events.StatusDeclined {
				t.Fatalf("precondition: status %d, want declined", st)
			}
			a.hook(nil, nil)
			if tc.process == "restarted" {
				a.stop(t)
			} else {
				a.untilIdle(t, time.Hour) // answers.sealed cannot be read
			}
			if err := os.WriteFile(path, left, 0o600); err != nil {
				t.Fatal(err)
			}
			a.elsewhere(t, id, tc.webApp)
			if tc.process == "restarted" {
				a.restart(t)
				a.untilIdle(t, 0)
			} else if d := a.after(t, 30*time.Second); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			if st := a.status(t, id); st != tc.webApp {
				t.Errorf("status %d, want the web app's %d", st, tc.webApp)
			}
			if log := a.answerLog(t); len(log.Intents) != 0 {
				t.Errorf("intents left: %+v", log.Intents)
			}
			if n := len(a.f.SentMail()); n != 1 {
				t.Errorf("%d emails, want 1", n)
			}
		})
	}
}

// The occurrences of a series still to be reset when the status is tried
// again: one the organizer removed does not hold the answer up, and one the
// person answered since in Proton's web app keeps that answer.
func TestRetriedResetsFollowTheRows(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"removed", "answered elsewhere", "unchanged"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			var master, exception string
			a := newAnswerRig(t, series(&master, &exception))
			a.hook(nil, failing(http.StatusServiceUnavailable, func(req *http.Request) bool {
				return isStatus(req) && strings.Contains(req.URL.Path, strings.TrimRight(exception, "="))
			}))
			wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
			a.untilIdle(t, 30*time.Second)
			want := events.StatusNeedsAction
			switch what {
			case "removed":
				a.f.DeleteEvent(a.cal, exception)
			case "answered elsewhere":
				want = events.StatusDeclined
				a.elsewhere(t, exception, want)
			}
			a.hook(nil, nil)
			if d := a.after(t, 30*time.Second); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
			if st := a.status(t, master); st != events.StatusAccepted {
				t.Errorf("the series' status %d, want accepted", st)
			}
			if what != "removed" && a.status(t, exception) != want {
				t.Errorf("the occurrence's status %d, want %d", a.status(t, exception), want)
			}
		})
	}
}

// The person changes the reminders while their answer's status waits: the
// last ones stay, whether the save comes between two tries or during one.
func TestAlarmsChangedWhileAnAnswerIsPendingWin(t *testing.T) {
	t.Parallel()
	for _, during := range []bool{false, true} {
		t.Run(map[bool]string{false: "between two tries", true: "during a try"}[during], func(t *testing.T) {
			t.Parallel()
			r := newRig(t, protontest.Options{}, seedInvitation(nil))
			blocked := make(chan struct{}, 8)
			r.svc.OnWriteWait(func(string) { blocked <- struct{}{} })
			a := startAnswerRig(t, r)
			served := a.get(t)
			a.pendingStatus(t, edit(t, partstat(t, served, "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M"))
			newer := edit(t, served, "TRIGGER:-PT30M", "TRIGGER:-PT5M")
			if during {
				writing, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					if isPersonal(req) {
						once.Do(func() { close(writing); <-release })
					}
					return nil, nil
				})
				var wg sync.WaitGroup
				var rec *httptest.ResponseRecorder
				wg.Go(func() { rec = a.putDAV(t, newer) })
				await(t, writing, "the reminders' write")
				a.clk.advance(30 * time.Second)
				a.tick <- time.Time{}
				await(t, blocked, "the retried answer to wait for the calendar")
				close(release)
				wg.Wait()
				wantAnswer(t, rec, http.StatusNoContent, "")
			} else {
				a.hook(nil, nil)
				wantAnswer(t, a.putDAV(t, newer), http.StatusNoContent, "")
				if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); len(in.Alarms) != 0 {
					t.Errorf("alarms %+v kept, want none: newer ones are written", in.Alarms)
				}
				a.clk.advance(30 * time.Second)
				a.tick <- time.Time{}
			}
			a.untilIdle(t, 0)
			contains(t, "the next GET", a.get(t), "TRIGGER:-PT5M\r\n", "PARTSTAT=ACCEPTED:mailto:"+answerMe)
			a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
		})
	}
}

// The event's colour changes while an answer with new reminders waits its
// turn, is being sent, or waits for a retry: the reminders are written with
// the colour the event has by then.
func TestAnswerKeepsAColourChangedMeanwhile(t *testing.T) {
	t.Parallel()
	const pink = "#EC3E7C"
	for _, when := range []string{"queued", "queued behind the same answer", "during the send", "before a retry"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
			recolour := func(partstat string) {
				e := invitation()
				e.Color = pink
				e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), meAttendee(partstat), 1)
				a.f.UpdateEvent(a.cal, id, e)
			}
			switch when {
			case "queued":
				a.queued(t, 1, body)(func() { recolour("NEEDS-ACTION") })
			case "queued behind the same answer":
				a.queued(t, 1, body)(func() { recolour("ACCEPTED") })
			case "during the send":
				a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
					recolour("NEEDS-ACTION")
					return send()
				}, nil)
				wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
			case "before a retry":
				a.pendingStatus(t, body)
				recolour("NEEDS-ACTION")
				a.hook(nil, nil)
				a.after(t, 30*time.Second)
			}
			c := a.f.PersonalCalls()
			if len(c) != 1 || string(c[0].Body["Color"]) != `"`+pink+`"` {
				t.Errorf("personal calls %+v, want one with the new colour", c)
			}
			contains(t, "the next GET", a.get(t), "TRIGGER:-PT10M\r\n")
		})
	}
}

// One answer that cannot go on, its calendar unreadable or its event one
// that crashes pcb, does not hold up the next.
func TestStuckAnswerDoesNotBlockTheOthers(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"unreadable", "a panic", "a busy calendar"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			var first, second string
			r := newRig(t, protontest.Options{}, seedInvitation(&first))
			other := r.f.AddCalendar(r.f.Username, protontest.Calendar{Name: "Other"})
			seedInvitation(&second)(r.f, other)
			var armed, panicked atomic.Bool
			r.svc.SetWriteFault(func(stage string) error {
				if what == "a panic" && stage == "refresh" && armed.Load() && panicked.CompareAndSwap(false, true) {
					panic("an event pcb does not expect")
				}
				return nil
			})
			a := startAnswerRig(t, r)
			if what == "a busy calendar" {
				a.svc.SetPreSendBudget(5 * time.Second)
			}
			a.pendingStatus(t, nil)
			otherURL := caldavURL("", answerID, other, invUID+".ics")
			served := a.do(t.Context(), http.MethodGet, otherURL, nil).Body.Bytes()
			wantAnswer(t, a.do(t.Context(), http.MethodPut, otherURL, partstat(t, served, "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
			a.untilIdle(t, 30*time.Second)
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if what == "unreadable" && a.isReadBack(req) {
					return nil, errReset
				}
				return nil, nil
			})
			if what == "a busy calendar" {
				unlock, err := a.svc.LockCalendar(t.Context(), a.cal)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				// Its step needs the calendar first: before the email.
				if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { log.Intents[0].Step = store.StepSending; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			armed.Store(true)
			if d := a.after(t, 30*time.Second); d != 2*time.Minute {
				t.Errorf("waits %v, want 2 min for the stuck one", d)
			}
			log := a.answerLog(t)
			if len(log.Intents) != 1 || log.Intents[0].CalendarID != a.cal || log.Intents[0].Attempts != 1 {
				t.Errorf("intents %+v, want the stuck one alone", log.Intents)
			}
			if c := a.f.AttendeeCalls(); len(c) != 1 || c[0].EventID != second {
				t.Errorf("attendee calls %+v, want the other calendar's", c)
			}
		})
	}
}

// With nothing unfinished the worker sleeps: it looks once at Serve's start,
// and a sync pass does not stir it.
func TestNoUnfinishedAnswerNoWork(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	if d := a.idle(t); d != 0 {
		t.Errorf("waits %v with nothing to do, want 0 (no timer)", d)
	}
	a.s.next(t, false)
	a.s.next(t, false)
	select {
	case d := <-a.waits:
		t.Errorf("the worker looked again, then waits %v", d)
	case <-time.After(200 * time.Millisecond):
	}
}

// Serve ends while a resumed answer is at Proton: the call is cut, Serve
// waits for the worker's end, and the answer keeps its step for the next
// start.
func TestServeEndsItsAnswerWorker(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.pendingStatus(t, nil)
	calling := make(chan struct{})
	var once sync.Once
	var ended atomic.Bool
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if !isStatus(req) {
			return nil, nil
		}
		once.Do(func() { close(calling) })
		<-req.Context().Done()
		time.Sleep(200 * time.Millisecond) // a Serve that does not wait is back first
		ended.Store(true)
		return nil, req.Context().Err()
	})
	a.clk.advance(30 * time.Second)
	a.tick <- time.Time{}
	await(t, calling, "the retried status write")
	began := time.Now()
	a.stop(t)
	if !ended.Load() {
		t.Error("Serve returned while its worker was still at a call")
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("Serve took %v to end", d)
	}
	if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); in.Attempts != 0 {
		t.Errorf("%d attempts, want the cut one not counted", in.Attempts)
	}
	a.restart(t)
	a.untilIdle(t, 0)
	if st := a.status(t, id); st != events.StatusAccepted || len(a.f.SentMail()) != 1 {
		t.Errorf("status %d, %d emails after the next start; want accepted, one", st, len(a.f.SentMail()))
	}
}

// An answer still waiting for its turn when the switch is turned off sends
// nothing: 412, the client reads the event again.
func TestAnswerQueuedWhenSwitchedOffSendsNothing(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	codes := a.queued(t, 1, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))(func() {
		if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Equal(codes, []int{http.StatusPreconditionFailed}) {
		t.Errorf("answered %v, want 412", codes)
	}
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Errorf("writes %v, want none", o)
	}
	a.wantLog(t, "")
}

// The switch was turned off while pcb did not serve the account, and
// something left its answers there: the next start drops them.
func TestRestartWithTheSwitchOffDrops(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	in := a.killedAt(t, false, isUpload)
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
		t.Fatal(err)
	}
	a.restart(t)
	if d := a.idle(t); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	a.wantLog(t, "", store.ActivityAnswerDropped)
	if got := a.lastDetail(t); !strings.Contains(got, "turned off") {
		t.Errorf("dropped as %q, want the switch named", got)
	}
	if a.draft(t, in.DraftID) != mail.StateGone || len(a.order()) != 0 {
		t.Errorf("the draft reads %v, writes %v; want it deleted and nothing sent", a.draft(t, in.DraftID), a.order())
	}
}

// answerHub is a Hub that serves one account with the answers switch on and
// two invitations, inv@x and inv2@x, in one calendar.
type answerHub struct {
	*hubEnv
	h       *service.Hub
	id, cal string
	tr      *transport
	stop    func() error
	waits   chan time.Duration // as answerRig's; nothing ends a wait but an answer that does
}

func newAnswerHub(t *testing.T) *answerHub {
	t.Helper()
	a := &answerHub{hubEnv: newHubEnv(t), tr: &transport{}, waits: make(chan time.Duration, 256)}
	a.f = protontest.New(t, protontest.Options{Now: a.clk.Now})
	a.cfg.Proton.BaseURL = a.f.URL
	a.http = &http.Client{Timeout: 30 * time.Second, Transport: a.tr}
	a.sleep = func(ctx context.Context, d time.Duration) error {
		if d < 10*time.Second { // a retry; the sync loop's own waits last until the test ends
			return ctx.Err()
		}
		<-ctx.Done()
		return ctx.Err()
	}
	a.cal = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Work"})
	seedInvitation(nil)(a.f, a.cal)
	seedInvitation(nil, func(e *protontest.Event) {
		e.UID = "inv2@x"
		e.Card = strings.Replace(e.Card, "UID:"+invUID, "UID:inv2@x", 1)
	})(a.f, a.cal)
	a.h = a.open(t)
	a.h.SkipSRP(func(username string) (api.Tokens, string) { return a.f.Login(t, username), a.f.UserID(username) })
	a.h.AlsoOnOpen(func(l *service.Local) {
		l.SetAnswerTimer(func(d time.Duration) <-chan time.Time { a.waits <- d; return nil })
	})
	res, err := a.h.Login(t.Context(), service.LoginRequest{Username: a.f.Username, Password: a.f.Password})
	if err != nil {
		t.Fatal(err)
	}
	a.id = res.Account
	if _, err := a.h.SetAnswers(t.Context(), a.id, true); err != nil {
		t.Fatal(err)
	}
	r := newServeRig(a.h)
	_, a.stop = r.serve(t, r.options(true))
	r.waitPassed(t, a.id, 0)
	return a
}

func (a *answerHub) accept(t *testing.T, uid string) error {
	t.Helper()
	l := a.h.LocalOf(a.id)
	objs, err := l.ObjectsByUID(t.Context(), a.cal, []string{uid})
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.PutObject(service.WithAccountURL(t.Context()), a.cal, uid+".ics", partstat(t, objs[0].Data, "NEEDS-ACTION", "ACCEPTED"), service.Precondition{})
	return err
}

func (a *answerHub) log(t *testing.T) store.AnswerLog {
	t.Helper()
	// The sealer of the state: DPAPI on Windows, where the Hub chose it.
	sealer, err := service.NewSealer(a.dirs.State, layoutSealer(t, a.hubEnv), a.cfg.Secrets.KeyFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	log, err := store.NewAnswers(store.AccountDir(a.dirs.State, a.id), sealer).Load()
	if err != nil {
		t.Fatal(err)
	}
	return log
}

// Turning the switch off ends every unfinished answer, each named once in
// the activity, with no call to Proton when no draft is left; served or not.
func TestSwitchOffDropsPending(t *testing.T) {
	t.Parallel()
	for _, serving := range []bool{true, false} {
		t.Run(map[bool]string{true: "serving", false: "not serving"}[serving], func(t *testing.T) {
			t.Parallel()
			a := newAnswerHub(t)
			a.tr.set(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				if isStatus(req) {
					return protonSays(req, http.StatusServiceUnavailable, 0), nil
				}
				return send()
			})
			for _, uid := range []string{invUID, "inv2@x"} {
				if err := a.accept(t, uid); err != nil {
					t.Fatal(err)
				}
			}
			if log := a.log(t); len(log.Intents) != 2 {
				t.Fatalf("precondition: intents %+v, want two", log.Intents)
			}
			if !serving {
				if err := a.stop(); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int32
			a.tr.set(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				calls.Add(1)
				return send()
			})
			info, err := a.h.SetAnswers(t.Context(), a.id, false)
			if err != nil || info.Answers {
				t.Fatalf("SetAnswers off = %+v, %v", info, err)
			}
			log := a.log(t)
			if len(log.Intents) != 0 {
				t.Errorf("intents left: %+v", log.Intents)
			}
			dropped := 0
			for _, e := range log.Activity {
				if e.Kind == store.ActivityAnswerDropped {
					dropped++
					if !strings.Contains(e.Detail, "turned off") || !strings.Contains(e.Detail, "the reply had left") {
						t.Errorf("dropped as %q, want the switch named and that the reply had left", e.Detail)
					}
				}
			}
			if dropped != 2 || len(log.Activity) != 6 { // each: sent, pending, dropped
				t.Errorf("%d dropped of activity %+v, want 2 of 6", dropped, log.Activity)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d calls to Proton, want none", n)
			}
		})
	}
}

// The switch is turned off while a reply is being sent: the call waits until
// that answer is wholly recorded, and leaves nothing unfinished.
func TestSwitchOffLetsInFlightFinish(t *testing.T) {
	t.Parallel()
	a := newAnswerHub(t)
	sending, release := make(chan struct{}), make(chan struct{})
	a.tr.set(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if isSend(req) {
			close(sending)
			<-release
		}
		return send()
	})
	answered := make(chan error, 1)
	go func() { answered <- a.accept(t, invUID) }()
	await(t, sending, "the send")
	// A client that gives up meanwhile changes nothing: the drop still runs.
	ctx, cancel := context.WithCancel(t.Context())
	off := make(chan error, 1)
	go func() {
		_, err := a.h.SetAnswers(ctx, a.id, false)
		off <- err
	}()
	for deadline := time.Now().Add(waitLimit); ; time.Sleep(5 * time.Millisecond) {
		st, err := store.LoadState(store.AccountDir(a.dirs.State, a.id))
		if err == nil && !st.Answers {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the switch never reads off")
		}
	}
	cancel()
	select {
	case err := <-off:
		off <- err
		t.Errorf("SetAnswers returned %v while the reply was being sent", err)
	case <-time.After(200 * time.Millisecond):
	}
	if log := a.log(t); len(log.Intents) != 1 {
		t.Errorf("intents %+v during the send, want the one in flight", log.Intents)
	}
	close(release)
	if err := <-answered; err != nil {
		t.Errorf("the answer in flight = %v, want it done", err)
	}
	if err := <-off; err != nil {
		t.Errorf("SetAnswers = %v", err)
	}
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	if c := a.f.AttendeeCalls(); len(c) != 1 || c[0].Status != events.StatusAccepted {
		t.Errorf("attendee calls %+v, want accepted", c)
	}
	if log := a.log(t); len(log.Intents) != 0 || len(log.Activity) != 1 || log.Activity[0].Kind != store.ActivityReplySent {
		t.Errorf("log %+v, want the reply sent and nothing left", log)
	}
}

// The status landed, the reminders did not, and the person then goes back,
// in Proton's web app, to the answer they had before: the retry sees a newer
// answer, not its own undone, and leaves it.
func TestRetryKeepsTheAnswerGivenBackElsewhere(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id, func(e *protontest.Event) {
		e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), meAttendee("ACCEPTED"), 1)
	}))
	body := edit(t, partstat(t, a.get(t), "ACCEPTED", "DECLINED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
	a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if st := a.status(t, id); st != events.StatusDeclined {
		t.Fatalf("precondition: status %d, want declined", st)
	}
	a.elsewhere(t, id, events.StatusAccepted)
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if st := a.status(t, id); st != events.StatusAccepted {
		t.Errorf("status %d, want the web app's accepted", st)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityAnswerDropped)
}

// Unfinished answers that cannot be ended do not keep the switch on: it is
// off, and the error says what is left.
func TestSwitchOffThatCannotDropSaysSo(t *testing.T) {
	t.Parallel()
	a := newAnswerHub(t)
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.AccountDir(a.dirs.State, a.id), "answers.sealed")
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := a.h.SetAnswers(t.Context(), a.id, false)
	if exitcode.From(err) != exitcode.Blocked || !strings.Contains(err.Error(), "unfinished answers could not be ended") {
		t.Errorf("SetAnswers off = %v, want Blocked, naming the unfinished answers", err)
	}
	if st, serr := store.LoadState(store.AccountDir(a.dirs.State, a.id)); serr != nil || st.Answers || info.Answers {
		t.Errorf("the switch reads on (%v), want off", serr)
	}
}

// The invitation has another organizer by the time the answer resumes, its
// SEQUENCE unchanged: the reply was for the first one, nobody gets it.
func TestResumeToAnotherOrganizerIsDropped(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	in := a.killedAt(t, false, isUpload)
	e := invitation()
	e.Card = strings.ReplaceAll(e.Card, answerBoss, "deputy@example.org")
	a.f.UpdateEvent(a.cal, id, e)
	a.restart(t)
	if d := a.idle(t); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 || a.draft(t, in.DraftID) != mail.StateGone {
		t.Errorf("writes %v, %d emails, the draft reads %v; want nothing sent, the draft deleted", o, len(a.f.SentMail()), a.draft(t, in.DraftID))
	}
	a.wantLog(t, "", store.ActivityAnswerDropped)
	if got := a.lastDetail(t); !strings.Contains(got, "the organizer changed the event") {
		t.Errorf("dropped as %q", got)
	}
}

// wasAccepted seeds an invitation the account accepted long ago.
func wasAccepted(e *protontest.Event) {
	e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), meAttendee("ACCEPTED"), 1)
}

// cutReadBack lets the status writes through and fails every read of the
// rows after one.
func (a *answerRig) cutReadBack() func(*http.Request) (*http.Response, error) {
	var written atomic.Bool
	return func(req *http.Request) (*http.Response, error) {
		if isStatus(req) {
			written.Store(true)
		}
		if a.isReadBack(req) && written.Load() {
			return nil, errReset
		}
		return nil, nil
	}
}

// Proton took the status but could not be read back, and the person then
// goes back, in the web app, to the answer they had before: the retry knows
// its own answer was given, and leaves theirs. The activity says what
// failed.
func TestRetryAfterACutReadBackOverwritesNothing(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id, wasAccepted))
	a.hook(nil, a.cutReadBack())
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "ACCEPTED", "DECLINED")), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
	if got := a.lastDetail(t); got != "Proton could not be read back to check it" {
		t.Errorf("pending as %q, want the failed read back named", got)
	}
	a.elsewhere(t, id, events.StatusAccepted)
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if s := a.statuses(); !slices.Equal(s, []int{2, 3}) || a.status(t, id) != events.StatusAccepted {
		t.Errorf("statuses %v, want pcb's declined then the web app's accepted", s)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityAnswerDropped)
}

// The same when Serve ends during that read back: what the try did is kept
// for the next start.
func TestServeStopDuringTheReadBackOverwritesNothing(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id, wasAccepted))
	a.pendingStatus(t, partstat(t, a.get(t), "ACCEPTED", "DECLINED"))
	reading := make(chan struct{})
	var written atomic.Bool
	var once sync.Once
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isStatus(req) {
			written.Store(true)
		}
		if a.isReadBack(req) && written.Load() {
			once.Do(func() { close(reading) })
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return nil, nil
	})
	a.clk.advance(30 * time.Second)
	a.tick <- time.Time{}
	await(t, reading, "the read back")
	a.stop(t)
	a.elsewhere(t, id, events.StatusAccepted)
	a.restart(t)
	a.untilIdle(t, 0)
	if st := a.status(t, id); st != events.StatusAccepted || len(a.order()) != 0 {
		t.Errorf("status %d, writes %v after the restart; want the web app's accepted and none", st, a.order())
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityAnswerDropped)
}

// While the send's outcome is unknown the row shows the answer (given
// elsewhere too), then the one before again: the answer no longer holds.
func TestAnswerSeenThenTakenBackIsDropped(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id, wasAccepted))
	a.killedOn(t, partstat(t, a.get(t), "ACCEPTED", "DECLINED"), false, isSend)
	a.elsewhere(t, id, events.StatusDeclined)
	a.restart(t)
	if d := a.idle(t); d != 2*time.Minute {
		t.Fatalf("waits %v, want 2 min", d)
	}
	a.elsewhere(t, id, events.StatusAccepted)
	if d := a.after(t, 2*time.Minute); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	a.wantLog(t, "", store.ActivityAnswerDropped)
}

// An occurrence was reset, the read back was cut, and the person then
// answers that occurrence again in the web app, as before: it is not reset
// a second time.
func TestRetryKeepsAnOccurrenceAnsweredAgain(t *testing.T) {
	t.Parallel()
	var master, exception string
	a := newAnswerRig(t, series(&master, &exception))
	a.hook(nil, a.cutReadBack())
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if st := a.status(t, exception); st != events.StatusNeedsAction {
		t.Fatalf("precondition: the occurrence's status %d, want it reset", st)
	}
	a.elsewhere(t, exception, events.StatusAccepted)
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if st := a.status(t, exception); st != events.StatusAccepted {
		t.Errorf("the occurrence's status %d, want the web app's accepted", st)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
}

// An answer's status waits, the person answers otherwise in the web app,
// then answers again from the calendar app, which shows that: the waiting
// answer is over, and the new one is given at once, the same or not.
func TestAnswerAgainAfterAChangeElsewhereIsGiven(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		partstat string
		status   int
	}{"the same answer": {"ACCEPTED", events.StatusAccepted}, "a different answer": {"TENTATIVE", events.StatusTentative}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			r := newRig(t, protontest.Options{}, seedInvitation(&id))
			r.svc.SetPreSendBudget(5 * time.Second)
			a := startAnswerRig(t, r)
			a.pendingStatus(t, nil)
			a.elsewhere(t, id, events.StatusDeclined)
			a.hook(nil, nil)
			a.s.next(t, false)
			wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "DECLINED", tc.partstat)), http.StatusNoContent, "")
			if n := len(a.f.SentMail()); n != 2 {
				t.Errorf("%d emails, want the first answer's and this one's", n)
			}
			if st := a.status(t, id); st != tc.status {
				t.Errorf("status %d, want %d", st, tc.status)
			}
			a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityAnswerDropped, store.ActivityReplySent)
		})
	}
}

// A different answer behind one whose status waits: that one is finished
// first, at once, without waiting for its next try.
func TestDifferentAnswerFinishesTheWaitingOne(t *testing.T) {
	t.Parallel()
	var id string
	r := newRig(t, protontest.Options{}, seedInvitation(&id))
	r.svc.SetPreSendBudget(5 * time.Second)
	a := startAnswerRig(t, r)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "DECLINED")
	a.pendingStatus(t, nil)
	a.hook(nil, nil)
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 2 || !slices.Equal(a.statuses(), []int{3, 2}) {
		t.Errorf("%d emails, statuses %v; want accepted, then declined", n, a.statuses())
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded, store.ActivityReplySent)
}

// bumped is the invitation with its SEQUENCE raised by the organizer.
func bumped() protontest.Event {
	e := invitation()
	e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1)
	return e
}

// The organizer changes the event while the reply is being sent: the caller
// is told that the answer was given up and why, not that pcb will record it.
func TestDroppedAnswerSaysSoToItsCaller(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		a.f.UpdateEvent(a.cal, id, bumped())
		return send()
	}, nil)
	out, err := a.svc.Answer(t.Context(), a.cal, invUID, service.AnswerWrite{Answer: mail.AnswerAccepted, From: answerMe, Organizer: answerBoss})
	if want := (service.AnswerOutcome{Reply: "sent", Dropped: "the organizer changed the event"}); err != nil || out != want {
		t.Errorf("answer = %+v, %v; want %+v", out, err, want)
	}
	a.wantNothingRecorded(t)
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityAnswerDropped)
}

// The same for an answer without an email: nothing was sent nor written, so
// the calendar app is refused, 412, and reads the event again.
func TestDroppedAnswerWithoutAnEmailIs412(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "PARTSTAT=ACCEPTED:mailto:"+answerMe, "SCHEDULE-AGENT=CLIENT;PARTSTAT=ACCEPTED:mailto:"+answerMe)
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		// The intent is there: the next read is the one before the status.
		if log, err := a.answers().Load(); a.isReadBack(req) && err == nil && len(log.Intents) == 1 {
			a.f.UpdateEvent(a.cal, id, bumped())
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, body), http.StatusPreconditionFailed, "")
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
	a.wantLog(t, "", store.ActivityAnswerDropped)
}

// moved is the invitation a day later, its SEQUENCE unchanged.
func moved() protontest.Event {
	e := invitation()
	e.Start, e.End = base+day, base+day+3600
	e.Card = strings.NewReplacer(stamp(base), stamp(base+day), stamp(base+3600), stamp(base+day+3600)).Replace(e.Card)
	return e
}

// The organizer moved the meeting without raising its SEQUENCE before the
// email left: the person never saw that time, nobody is told they come. What
// changes neither the times nor the recurrence keeps the answer, and an
// intent of an earlier pcb, which did not keep them, goes on.
func TestResumeToAMovedMeetingIsDropped(t *testing.T) {
	t.Parallel()
	renamed := invitation()
	renamed.Card = strings.Replace(renamed.Card, "SUMMARY:Board review", "SUMMARY:Board review (room 2)", 1)
	for _, tc := range []struct {
		name   string
		at     func(*http.Request) bool
		to     protontest.Event
		older  bool
		emails int
	}{
		{"moved, prepared", isUpgrade, moved(), false, 0},
		{"moved, upgraded", isNewDraft, moved(), false, 0},
		{"moved, drafted", isUpload, moved(), false, 0},
		{"renamed", isUpload, renamed, false, 1},
		{"moved, an earlier pcb's intent", isUpload, moved(), true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id, autoAdded))
			in := a.killedAt(t, false, tc.at)
			if in.Meeting == "" {
				t.Error("the intent keeps no digest of the meeting")
			}
			if tc.older {
				if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { log.Intents[0].Meeting = ""; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			a.f.UpdateEvent(a.cal, id, tc.to)
			a.restart(t)
			if d := a.idle(t); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			if n := len(a.f.SentMail()); n != tc.emails || len(a.f.AttendeeCalls()) != tc.emails {
				t.Errorf("%d emails, statuses %v; want %d of each", n, a.statuses(), tc.emails)
			}
			if tc.emails > 0 {
				a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusRecorded)
				return
			}
			a.wantLog(t, "", store.ActivityAnswerDropped)
			if got := a.lastDetail(t); !strings.Contains(got, "the organizer changed the event") || !strings.Contains(got, "no reply was sent") {
				t.Errorf("dropped as %q", got)
			}
			if in.DraftID != "" && a.draft(t, in.DraftID) != mail.StateGone {
				t.Error("the draft is still there")
			}
		})
	}
}

// Reminders that Proton refuses for good do not keep the answer unfinished:
// its status is recorded, and the activity says the reminders were refused.
// Any other failure of theirs is tried again.
func TestRefusedRemindersEndTheAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		code   int
		ends   bool
	}{
		{"refused", http.StatusUnprocessableEntity, 2001, true},
		{"too many requests", http.StatusTooManyRequests, 0, false},
		{"no usable answer", http.StatusServiceUnavailable, 0, false},
	} {
		for _, retried := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: ", at once", true: ", in a retry"}[retried], func(t *testing.T) {
				t.Parallel()
				a := newAnswerRig(t, seedInvitation(nil))
				body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
				refuse := func(req *http.Request) (*http.Response, error) {
					if isPersonal(req) {
						return protonSays(req, tc.status, tc.code), nil
					}
					return nil, nil
				}
				log := []store.ActivityKind{store.ActivityReplySent}
				var wait time.Duration
				if retried {
					a.pendingStatus(t, body)
					a.hook(nil, refuse)
					wait = a.after(t, 30*time.Second)
					log = append(log, store.ActivityStatusPending)
				} else {
					a.hook(nil, refuse)
					wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
					a.untilIdle(t, map[bool]time.Duration{true: 0, false: 30 * time.Second}[tc.ends])
				}
				if !slices.Equal(a.statuses(), []int{3}) {
					t.Errorf("statuses %v, want accepted", a.statuses())
				}
				if tc.ends {
					a.wantLog(t, "", append(log, store.ActivityStatusRecorded)...)
					if got := a.lastDetail(t); !strings.Contains(got, "Proton refused the reminders") || !strings.Contains(got, "2001") {
						t.Errorf("recorded with %q, want the refused reminders named", got)
					}
					if wait != 0 {
						t.Errorf("waits %v, want nothing left", wait)
					}
					return
				}
				if !retried {
					log = append(log, store.ActivityStatusPending)
				}
				if in := a.wantLog(t, store.StepSent, log...); len(in.Alarms) != 1 {
					t.Errorf("alarms %+v, want the PUT's kept", in.Alarms)
				}
			})
		}
	}
}

// The person saves newer reminders alone while their answer, with older
// ones, waits for its turn or for the organizer's keys: the newer ones stay.
func TestRemindersSavedWhileAnAnswerWaitsWin(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"queued", "queued behind the same answer", "queued behind the same unfinished answer", "reading the organizer's keys"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			served := a.get(t)
			body := edit(t, partstat(t, served, "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
			newer := edit(t, served, "TRIGGER:-PT30M", "TRIGGER:-PT5M")
			save := func() { wantAnswer(t, a.putDAV(t, newer), http.StatusNoContent, "") }
			emails := 1
			switch when {
			case "queued":
				if codes := a.queued(t, 1, body)(save); !slices.Equal(codes, []int{http.StatusNoContent}) {
					t.Errorf("answered %v, want 204", codes)
				}
			case "queued behind the same answer":
				emails = 0
				a.queued(t, 1, body)(func() { save(); a.elsewhere(t, id, events.StatusAccepted) })
			case "queued behind the same unfinished answer":
				a.pendingStatus(t, nil)
				a.queued(t, 1, body)(save)
				a.after(t, 30*time.Second)
			case "reading the organizer's keys":
				var once sync.Once
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					if isLookup(req) {
						once.Do(save)
					}
					return nil, nil
				})
				wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
			}
			contains(t, "the next GET", a.get(t), "TRIGGER:-PT5M\r\n", "PARTSTAT=ACCEPTED:mailto:"+answerMe)
			if n := len(a.f.SentMail()); n != emails {
				t.Errorf("%d emails, want %d", n, emails)
			}
		})
	}
}

// Serve stops while a resumed answer uploads its ICS: the answer is not
// given up. Its draft was deleted, or is still there, and the next start
// sends one email.
func TestServeStopDuringAResumedUploadKeepsTheAnswer(t *testing.T) {
	t.Parallel()
	for _, deleted := range []bool{true, false} {
		t.Run(map[bool]string{true: "draft deleted", false: "draft left"}[deleted], func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			was := a.killedAt(t, false, isUpload)
			a.reopen(t)
			a.wire()
			uploading := make(chan struct{})
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				switch {
				case isUpload(req):
					close(uploading)
					<-req.Context().Done()
					return nil, req.Context().Err()
				case !deleted && req.URL.Path == "/mail/v4/messages/delete":
					return nil, errReset
				}
				return nil, nil
			})
			a.run(t)
			await(t, uploading, "the resumed upload")
			a.stop(t)
			step, draft, state := store.StepUpgraded, "", mail.StateGone
			if !deleted {
				step, draft, state = store.StepDrafted, was.DraftID, mail.StateDraft
			}
			if in := a.wantLog(t, step); in.DraftID != draft || in.Attempts != 0 {
				t.Errorf("intent %+v, want draft %q and no attempt counted", in, draft)
			}
			if st := a.draft(t, was.DraftID); st != state {
				t.Errorf("the draft reads %v, want %v", st, state)
			}
			a.restart(t)
			a.untilIdle(t, 0)
			if n := len(a.f.SentMail()); n != 1 || a.status(t, id) != events.StatusAccepted {
				t.Errorf("%d emails, status %d after the next start; want one, accepted", n, a.status(t, id))
			}
			a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusRecorded)
		})
	}
}

// The upgrade a resumed answer needs is refused for good once its draft
// exists: the answer ends, and so does its draft.
func TestRefusedUpgradeDeletesTheDraft(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	in := a.killedAt(t, false, isUpload)
	e := invitation()
	e.AddressKeyPacket = true // the organizer's update added the row again
	a.f.UpdateEvent(a.cal, id, e)
	a.reopen(t)
	a.wire()
	a.hook(nil, failing(http.StatusUnprocessableEntity, isUpgrade))
	a.run(t)
	if d := a.idle(t); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	a.wantNothingRecorded(t)
	a.wantLog(t, "", store.ActivityReplyNotSent)
	if st := a.draft(t, in.DraftID); st != mail.StateGone || strings.Contains(a.lastDetail(t), "still in Proton Mail") {
		t.Errorf("the draft reads %v, the activity %q; want it deleted", st, a.lastDetail(t))
	}
}

// Whatever keeps the switch-off from ending the unfinished answers, the
// worker of a running Serve looks at them at once.
func TestSwitchOffThatCannotDropWakesTheWorker(t *testing.T) {
	t.Parallel()
	a := newAnswerHub(t)
	select { // Serve's start
	case <-a.waits:
	case <-time.After(waitLimit):
		t.Fatal("the worker never came to rest")
	}
	path := filepath.Join(store.AccountDir(a.dirs.State, a.id), "answers.sealed")
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.h.SetAnswers(t.Context(), a.id, false); exitcode.From(err) != exitcode.Blocked {
		t.Fatalf("SetAnswers off = %v, want Blocked", err)
	}
	select {
	case <-a.waits:
	case <-time.After(2 * time.Second):
		t.Error("the worker did not look again")
	}
}

// notKept answers the status writes of the row id (every row's when it is
// "") as done, and keeps nothing of them.
func notKept(id string) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		if isStatus(req) && strings.Contains(req.URL.Path, id) {
			return protonSays(req, http.StatusOK, 1000), nil
		}
		return nil, nil
	}
}

// Proton said it took the status, and the rows read after that do not show
// it: the rows decide. Nobody answered elsewhere, so the retry writes it
// again, and a client that repeats its PUT meanwhile gets no second email.
func TestAcknowledgedStatusNotShownIsWrittenAgain(t *testing.T) {
	t.Parallel()
	for _, repeated := range []bool{false, true} {
		t.Run(map[bool]string{false: "retried", true: "repeated, then retried"}[repeated], func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
			a.hook(nil, notKept(""))
			wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
			a.untilIdle(t, 30*time.Second)
			a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
			a.hook(nil, nil)
			if repeated {
				wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
				a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
			}
			if d := a.after(t, 30*time.Second); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			if n := len(a.f.SentMail()); n != 1 || a.status(t, id) != events.StatusAccepted {
				t.Errorf("%d emails, status %d; want one, accepted", n, a.status(t, id))
			}
			a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
		})
	}
}

// The same for an occurrence's reset: it is made again.
func TestAcknowledgedResetNotShownIsMadeAgain(t *testing.T) {
	t.Parallel()
	var master, exception string
	a := newAnswerRig(t, series(&master, &exception))
	a.hook(nil, notKept(exception))
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if m, x := a.status(t, master), a.status(t, exception); m != events.StatusAccepted || x != events.StatusAccepted {
		t.Fatalf("precondition: statuses %d and %d, want the series answered and the occurrence not reset", m, x)
	}
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if st := a.status(t, exception); st != events.StatusNeedsAction {
		t.Errorf("the occurrence's status %d, want it reset", st)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
}

// unsentAnswer leaves an "accepted" whose email has not left, its draft
// made, in a running Serve: the organizer's keys could not be read. Its next
// try is in 2 min. budget, when set, is the writes' pre-send one.
func (a *answerRig) unsentAnswer(t *testing.T, budget time.Duration) {
	t.Helper()
	a.killedAt(t, false, isUpload)
	a.reopen(t)
	if budget > 0 {
		a.svc.SetPreSendBudget(budget)
	}
	a.hook(nil, failing(http.StatusForbidden, isLookup))
	a.wire()
	a.run(t)
	a.untilIdle(t, 2*time.Minute)
	a.wantLog(t, store.StepDrafted)
}

// The organizer moves the meeting without raising its SEQUENCE while an
// answer to it has not left. The same answer to the new time is another one:
// the first is dropped and this one sent.
func TestSameAnswerToTheMovedMeetingIsGiven(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.unsentAnswer(t, 0)
	a.f.UpdateEvent(a.cal, id, moved())
	a.s.next(t, false)
	a.hook(nil, nil)
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	if m := a.f.SentMail(); len(m) != 1 || !strings.Contains(m[0].ICS, stamp(base+day)) {
		t.Errorf("emails %+v, want one, for the new time", m)
	}
	if st := a.status(t, id); st != events.StatusAccepted {
		t.Errorf("status %d, want accepted", st)
	}
	a.wantLog(t, "", store.ActivityAnswerDropped, store.ActivityReplySent)
}

// A different answer has the unfinished one finished first. The email that
// starts then goes to its end whatever becomes of that PUT: its client hangs
// up, or its budget ends, which it is told at once.
func TestEmailOfTheEarlierAnswerOutlivesThePUT(t *testing.T) {
	t.Parallel()
	for name, budget := range map[string]time.Duration{"the client hangs up": 0, "the budget ends": 3 * time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			a.unsentAnswer(t, budget)
			body := partstat(t, a.get(t), "NEEDS-ACTION", "DECLINED")
			ctx, hangUp := context.WithCancel(t.Context())
			defer hangUp()
			over := make(chan struct{}) // the PUT
			a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				if budget == 0 {
					hangUp()
				}
				select {
				case <-over:
				case <-req.Context().Done():
				case <-time.After(waitLimit):
					t.Error("the PUT waits for the email")
				}
				return send()
			}, nil)
			res := a.do(ctx, http.MethodPut, a.url(), body)
			close(over)
			if budget > 0 {
				wantAnswer(t, res, http.StatusServiceUnavailable, "answer-in-flight")
			}
			a.untilIdle(t, 0)
			if n := len(a.f.SentMail()); n != 1 || a.status(t, id) != events.StatusAccepted {
				t.Errorf("%d emails, status %d; want the earlier answer's alone, accepted", n, a.status(t, id))
			}
			a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusRecorded)
		})
	}
}

// An answer that finds its answer given while it waited its turn (the row
// shows it) writes only its reminders: a save of them, as an alarm-only PUT
// is. Like that save, it takes the rows it wrote out of the answers that
// waited before it, whose reminders are older, and leaves those of the
// answers that came after it, whose reminders are newer.
func TestEqualAnswerReplacesOlderWaitingAlarms(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT5M")
	older, releaseOlder := a.svc.HoldAlarms(a.cal, invUID, id)
	defer releaseOlder()
	var newer func() []string
	a.queued(t, 1, body)(func() {
		a.elsewhere(t, id, events.StatusAccepted)
		var release func()
		newer, release = a.svc.HoldAlarms(a.cal, invUID, id)
		t.Cleanup(release)
	})
	contains(t, "the next GET", a.get(t), "TRIGGER:-PT5M\r\n", "PARTSTAT=ACCEPTED:mailto:"+answerMe)
	if got := older(); len(got) != 0 {
		t.Errorf("an answer that waited before still holds reminders for %v, older than the ones written", got)
	}
	if got := newer(); !slices.Equal(got, []string{id}) {
		t.Errorf("an answer that came after holds %v, want its own reminders for %s kept", got, id)
	}
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails, want none: the answer was already given", n)
	}
}
