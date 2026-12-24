package service_test

// What becomes of a meeting's save when its journal cannot be written, when its
// meeting changes in Proton before it is taken up, and when Proton is out of
// reach by then.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

var errDisk = errors.New("no space left on device")

// journalStage names what a write of the journal records of the meeting's run:
// its step or, while it sends, "<email> <outcome>" of the last email begun.
func journalStage(log store.InviteLog) string {
	for _, run := range log.Runs {
		if run.UID != meetUID {
			continue
		}
		if run.Step != store.InviteStepSending {
			return string(run.Step)
		}
		for i, e := range slices.Backward(run.Emails) {
			if e.Outcome != "" {
				return string(rune('0'+i)) + " " + string(e.Outcome)
			}
		}
		return "composed"
	}
	return "removal"
}

// journalFails makes the journal's writes fail at stages; from makes every
// later one fail too. It reports whether one did.
func (a *inviteRig) journalFails(from bool, stages ...string) (failed func() bool) {
	hit := false
	a.svc.SetInviteFault(func(log store.InviteLog) error {
		if slices.Contains(stages, journalStage(log)) || from && hit {
			hit = true
			return errDisk
		}
		return nil
	})
	return func() bool { return hit }
}

// takeUp resumes the meeting's run, the journal and Proton back in order.
func (a *inviteRig) takeUp(t *testing.T) error {
	t.Helper()
	a.svc.SetInviteFault(nil)
	return a.svc.ResumeInvite(t.Context(), a.cal, meetUID)
}

// The journal cannot be written at one step of a save, or from that step on.
// Whatever the client is answered, once the journal works again and the run
// left in it is taken up, or the refused save made again, each guest was told
// once, or is recorded as not told, and Proton holds what they were told.
func TestInviteJournalFails(t *testing.T) {
	t.Parallel()
	type want struct {
		status int
		again  bool     // the save must be made again in the end: nothing was sent
		untold []string // in the end, nil: everyone was told
		late   []string // told by the recovery alone
	}
	good, left, bad := http.StatusNoContent, http.StatusGatewayTimeout, http.StatusBadGateway
	for _, sc := range []struct {
		name    string
		guests  []string
		body    func(*testing.T, *inviteRig) string // nil: a delete
		success int
		emails  []string
		guest   []string // in the end
		stages  []struct {
			at       string
			once, on want
		}
	}{
		{"a new meeting", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, http.StatusCreated,
			[]string{"request:" + bob}, []string{bob}, []struct {
				at       string
				once, on want
			}{
				{"prepared", want{500, true, nil, nil}, want{500, true, nil, nil}},
				{"created", want{bad, true, nil, nil}, want{left, true, nil, nil}},
				{"composed", want{bad, true, nil, nil}, want{left, false, nil, nil}},
				{"0 drafted", want{bad, true, nil, nil}, want{left, false, nil, nil}},
				{"0 sending", want{bad, true, nil, nil}, want{left, true, nil, nil}},
				{"0 sent", want{201, false, nil, nil}, want{201, false, nil, nil}},
				{"told", want{201, false, nil, nil}, want{201, false, nil, nil}},
				{"removal", want{201, false, nil, nil}, want{201, false, nil, nil}},
			}},
		{"a change", []string{bob, cat}, func(t *testing.T, a *inviteRig) string {
			return adding(titled(dropping(t, a.body(t), cat)), sent(dora))
		}, good, []string{"cancel:" + cat, "update:" + bob, "request:" + dora}, []string{bob, dora}, []struct {
			at       string
			once, on want
		}{
			{"prepared", want{500, true, nil, nil}, want{500, true, nil, nil}},
			{"composed", want{bad, true, nil, nil}, want{left, false, nil, nil}},
			{"0 drafted", want{bad, true, nil, nil}, want{left, false, nil, nil}},
			{"0 sending", want{bad, true, nil, nil}, want{left, true, nil, nil}},
			{"0 sent", want{good, false, nil, nil}, want{good, false, nil, []string{bob, dora}}},
			{"1 drafted", want{good, false, []string{bob}, nil}, want{good, false, nil, []string{bob, dora}}},
			{"1 sending", want{good, false, []string{bob}, nil}, want{good, false, []string{bob}, []string{dora}}},
			{"1 sent", want{good, false, nil, nil}, want{good, false, nil, []string{dora}}},
			{"2 drafted", want{good, false, []string{"+" + dora}, nil}, want{good, false, nil, []string{dora}}},
			{"2 sending", want{good, false, []string{"+" + dora}, nil}, want{good, false, []string{"+" + dora}, nil}},
			{"2 sent", want{good, false, nil, nil}, want{good, false, nil, nil}},
			{"told", want{good, false, nil, nil}, want{good, false, nil, nil}},
			{"removal", want{good, false, nil, nil}, want{good, false, nil, nil}},
		}},
		{"a delete", []string{bob, cat}, nil, good, []string{"cancel:" + bob + "," + cat}, nil, []struct {
			at       string
			once, on want
		}{
			{"prepared", want{500, true, nil, nil}, want{500, true, nil, nil}},
			{"composed", want{bad, true, nil, nil}, want{left, false, nil, nil}},
			{"0 drafted", want{bad, true, nil, nil}, want{left, false, nil, nil}},
			{"0 sending", want{bad, true, nil, nil}, want{left, true, nil, nil}},
			{"0 sent", want{good, false, nil, nil}, want{good, false, nil, nil}},
			{"told", want{good, false, nil, nil}, want{good, false, nil, nil}},
			{"removal", want{good, false, nil, nil}, want{good, false, nil, nil}},
		}},
	} {
		for _, st := range sc.stages {
			for how, w := range map[string]want{"once": st.once, "from then on": st.on} {
				t.Run(sc.name+"/"+st.at+"/"+how, func(t *testing.T) {
					t.Parallel()
					a := newInviteRig(t, inviteOptions{guests: sc.guests, seed: withDora})
					body := ""
					if sc.body != nil {
						body = sc.body(t, a)
					}
					save := func() int {
						if sc.body == nil {
							return a.remove(t).Code
						}
						return a.save(t, body).Code
					}
					failed := a.journalFails(how != "once", st.at)
					if how == "once" {
						fault, done := a.svc.InviteFault(), false
						a.svc.SetInviteFault(func(log store.InviteLog) error {
							if done {
								return nil
							}
							err := fault(log)
							done = err != nil
							return err
						})
					}
					if got := save(); got != w.status && (w.status != 500 || got < 500) {
						t.Errorf("answered %d, want %d", got, w.status)
					}
					if !failed() {
						t.Fatalf("the journal was never written at %q", st.at)
					}
					a.svc.SetInviteFault(nil)
					// What the client was answered is what is: its guests told and
					// Proton written on a success, else nothing of either.
					var during, holds []string
					for _, e := range sc.emails {
						if _, to, _ := strings.Cut(e, ":"); w.status < 300 && !slices.Contains(w.untold, to) && !slices.Contains(w.untold, "+"+to) && !slices.Contains(w.late, to) {
							during = append(during, e)
						}
					}
					if got := a.emails(); !slices.Equal(got, during) {
						t.Errorf("sent %v by the time of the answer %d, want %v", got, w.status, during)
					}
					title := "Planning"
					if holds = sc.guests; w.status < 300 {
						holds = nil
						for _, g := range sc.guest {
							if !slices.Contains(w.untold, "+"+g) && (g != dora || !slices.Contains(w.late, g)) {
								holds = append(holds, g)
							}
						}
						if sc.guests != nil {
							title = "Planning v2"
						}
					}
					switch rows := a.proton(t, meetUID); {
					case w.status < 300 && sc.guest == nil, sc.guests == nil && w.status != left && w.status >= 300:
						if len(rows) != 0 {
							t.Errorf("Proton holds %d rows by the time of the answer %d, want none", len(rows), w.status)
						}
					default:
						if h := a.wantGuests(t, holds...); h.value("SUMMARY") != title {
							t.Errorf("Proton holds %q by the time of the answer %d, want %q", h.value("SUMMARY"), w.status, title)
						}
					}
					if len(a.runs(t).Runs) > 0 {
						if err := a.takeUp(t); (err != nil) != w.again {
							t.Errorf("taken up: %v; want an error: %v", err, w.again)
						}
					}
					a.wantSettled(t)
					if w.again {
						if got := a.emails(); len(got) != 0 {
							t.Fatalf("sent %v before the save is made again, want nothing", got)
						}
						if got := save(); got != sc.success {
							t.Errorf("made again: %d, want %d", got, sc.success)
						}
					}
					var emails, guest []string
					for _, e := range sc.emails {
						if _, to, _ := strings.Cut(e, ":"); !slices.Contains(w.untold, to) && !slices.Contains(w.untold, "+"+to) {
							emails = append(emails, e)
						}
					}
					for _, g := range sc.guest {
						if !slices.Contains(w.untold, "+"+g) {
							guest = append(guest, g)
						}
					}
					if got := a.emails(); !slices.Equal(got, emails) {
						t.Errorf("sent %v, want %v", got, emails)
					}
					if got := a.untold(t); !slices.Equal(got, w.untold) {
						t.Errorf("not told %v, want %v", got, w.untold)
					}
					if sc.guest == nil {
						if rows := a.proton(t, meetUID); len(rows) != 0 {
							t.Errorf("Proton holds %d rows, want none", len(rows))
						}
					} else {
						a.wantGuests(t, guest...)
					}
					a.wantSettled(t)
					a.wantQuietLog(t)
				})
			}
		}
	}
}

// The record that the emails are over fails once: who was not told is recorded
// by the next write of the journal, at the latest the one that ends the run,
// which stays while it cannot be made.
func TestInviteNotToldSurvivesTheJournal(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stages []string
		kept   bool
	}{
		"the step alone":             {[]string{"told"}, false},
		"the outcome and the step":   {[]string{"1 not-sent", "2 drafted", "told"}, false},
		"until the run cannot end":   {[]string{"1 not-sent", "2 drafted", "told", "removal"}, true},
		"the run's end, and it only": {[]string{"removal"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
			body := adding(titled(dropping(t, a.body(t), cat)), sent(dora))
			a.hook(answersTo(map[int]sendFunc{1: refused, 2: refused}), nil)
			a.journalFails(false, tc.stages...)
			wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
			a.hook(nil, nil)
			if tc.kept {
				if len(a.runs(t).Runs) != 1 {
					t.Fatalf("the journal holds %+v, want the run it could not end", a.runs(t))
				}
				// What is not recorded as sent may be sent now: the run is the
				// journal's.
				if err := a.takeUp(t); err != nil {
					t.Error(err)
				}
			}
			a.svc.SetInviteFault(nil)
			a.wantSettled(t)
			told := map[string]bool{}
			for _, e := range a.emails() {
				_, to, _ := strings.Cut(e, ":")
				if told[to] {
					t.Errorf("%s was emailed twice: %v", to, a.emails())
				}
				told[to] = true
			}
			untold := a.untold(t)
			for email, entry := range map[string]string{bob: bob, dora: "+" + dora} {
				if told[email] == slices.Contains(untold, entry) {
					t.Errorf("%s: emailed %v, recorded as not told %v", email, told[email], untold)
				}
			}
			if h := a.held(t); slices.Contains(h.guests(), dora) != told[dora] || !slices.Contains(h.guests(), bob) {
				t.Errorf("Proton holds the guests %v; dora was invited: %v", h.guests(), told[dora])
			}
		})
	}
}

// The invites switch turned off while a save sends its emails: its later write of
// the journal leaves nobody not told, and turning the switch on again shows
// nobody either.
func TestInviteSwitchedOffDuringTheEmails(t *testing.T) {
	t.Parallel()
	for name, answers := range map[string]bool{"invites": true, "answers": false} {
		for when, late := range map[string]bool{"before the outcome is recorded": false, "while it is": true} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()
				a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
				forgotten := make(chan error, 1)
				off := func() {
					setInvites(t, a.env, answers, false)
					go func() { forgotten <- a.svc.ForgetNotTold(context.WithoutCancel(t.Context())) }()
				}
				var once sync.Once
				if late {
					// The journal is being written: the switch must wait for it, and
					// may not take the one it can read for the last.
					a.svc.SetInviteFault(func(log store.InviteLog) error {
						if len(log.NotTold) > 0 {
							once.Do(func() {
								off()
								select {
								case err := <-forgotten:
									forgotten <- err
								case <-time.After(200 * time.Millisecond):
								}
							})
						}
						return nil
					})
				}
				a.hook(answersTo(map[int]sendFunc{1: func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
					if !late {
						off()
						if err := <-forgotten; err != nil {
							t.Error(err)
						}
						forgotten <- nil
					}
					return refused(req, send)
				}}), nil)
				wantAnswer(t, a.save(t, titled(dropping(t, a.body(t), cat))), http.StatusNoContent, "")
				if err := <-forgotten; err != nil {
					t.Fatal(err)
				}
				if got := a.emails(); !slices.Equal(got, []string{"cancel:" + cat}) {
					t.Fatalf("sent %v, want the update refused", got)
				}
				setInvites(t, a.env, true, true)
				if got := a.untold(t); len(got) != 0 {
					t.Errorf("not told %v, want nobody", got)
				}
				if body := a.body(t); strings.Contains(body, "SCHEDULE-STATUS") {
					t.Errorf("switched on again, a guest is served as not told:\n%s", body)
				}
				a.wantActivity(t, "cancellation-sent "+cat, "guests-not-told "+bob)
				a.wantSettled(t)
			})
		}
	}
}

// Before a run taken up sends its first email, its meeting must still be there,
// and a new one as pcb made it: nobody is told of a meeting that is gone.
func TestInviteTakenUpWithoutItsMeeting(t *testing.T) {
	t.Parallel()
	retitle := func(t *testing.T, a *inviteRig) { a.webTitle(t) }
	gone := func(t *testing.T, a *inviteRig) { a.f.DeleteEvent(a.cal, a.proton(t, meetUID)[0].ID) }
	for _, tc := range []struct {
		name   string
		guests []string
		body   func(*testing.T, *inviteRig) string
		nth    int
		change func(*testing.T, *inviteRig)
		emails []string // in the end
		title  string   // Proton's in the end, "" for no meeting
	}{
		{"a new meeting deleted", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, 0, gone, nil, ""},
		{"a new meeting edited", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, 0, retitle, nil, "Mine now"},
		{"a changed meeting deleted", []string{bob}, func(t *testing.T, a *inviteRig) string { return titled(a.body(t)) }, 0, gone, nil, ""},
		{"deleted once one email left", []string{bob}, func(t *testing.T, a *inviteRig) string { return adding(titled(a.body(t)), sent(dan)) }, 1, gone,
			[]string{"update:" + bob}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: tc.guests})
			a.dies(t, tc.body(t, a), tc.nth, isDraft)
			tc.change(t, a)
			err := a.takeUp(t)
			if (err == nil) != (tc.emails != nil) {
				t.Errorf("taken up: %v", err)
			}
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want %v", got, tc.emails)
			}
			a.wantSettled(t)
			if got := a.untold(t); len(got) != 0 {
				t.Errorf("not told %v, want nobody: there is no meeting to tell them of", got)
			}
			if tc.title == "" {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want none", len(rows))
				}
			} else if h := a.wantGuests(t); h.value("SUMMARY") != tc.title {
				t.Errorf("Proton holds %q, want %q", h.value("SUMMARY"), tc.title)
			}
			a.wantQuietLog(t)
		})
	}
}

// dies saves body and has pcb die before the nth request that is names.
func (a *inviteRig) dies(t *testing.T, body string, nth int, is func(*http.Request) bool) {
	t.Helper()
	a.crashing(nth, false, is)
	defer a.hook(nil, nil)
	defer func() {
		if recover() == nil {
			t.Fatal("pcb did not die")
		}
	}()
	a.save(t, body)
}

// The meeting made to invite its guests was edited before the email turned out
// not to have left: it is no longer pcb's to delete, and the activity says that
// it stays without its guests.
func TestInviteUndoKeepsAnEditedMeeting(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lost bool // the create's answer, so that the journal names no row
		edit bool
	}{"edited": {edit: true}, "as made": {}, "its create's answer lost, edited": {lost: true, edit: true}, "its create's answer lost, as made": {lost: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{})
			if tc.lost {
				a.hook(nil, nil)
				a.crashing(0, true, a.isSync)
				func() {
					defer func() { _ = recover() }()
					a.save(t, newMeeting(bob))
				}()
			} else {
				a.hook(answersTo(map[int]sendFunc{0: unsent}), nil)
				wantAnswer(t, a.save(t, newMeeting(bob)), http.StatusGatewayTimeout, "invitation-outcome-unknown")
			}
			a.hook(nil, nil)
			if tc.edit {
				a.webTitle(t)
			}
			a.clk.advance(mail.SendGrace + time.Second)
			wantRefusalCode(t, a.takeUp(t), service.RefuseInvitationNotSent)
			a.wantSettled(t)
			if got := a.emails(); len(got) != 0 {
				t.Errorf("sent %v, want nothing", got)
			}
			rows := a.proton(t, meetUID)
			if !tc.edit {
				if len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want none", len(rows))
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("Proton holds %d rows, want the edited one kept", len(rows))
			}
			if h := a.wantGuests(t); h.value("SUMMARY") != "Mine now" {
				t.Errorf("Proton holds %q, want the edit", h.value("SUMMARY"))
			}
			if got := a.lastDetail(t); !strings.Contains(got, "kept without its guests") || !strings.Contains(got, "not invited") {
				t.Errorf("the activity says %q, want that the meeting was kept without its guests, who were not invited", got)
			}
		})
	}
}

// pcb dies as it drops the run of a meeting it kept: the activity says already
// that the meeting stays without its guests, which nothing would say later.
func TestInviteKeptMeetingIsSaidFirst(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{})
	a.hook(answersTo(map[int]sendFunc{0: unsent}), nil)
	wantAnswer(t, a.save(t, newMeeting(bob)), http.StatusGatewayTimeout, "invitation-outcome-unknown")
	a.hook(nil, nil)
	a.webTitle(t)
	a.clk.advance(mail.SendGrace + time.Second)
	died := false
	a.svc.SetInviteFault(func(log store.InviteLog) error {
		if journalStage(log) == "removal" {
			died = true
			panic("pcb dies")
		}
		return nil
	})
	func() {
		defer func() { _ = recover() }()
		_ = a.svc.ResumeInvite(t.Context(), a.cal, meetUID)
	}()
	if !died {
		t.Fatal("pcb did not die")
	}
	if got := a.lastDetail(t); !strings.HasPrefix(got, "the email's draft still read unsent 15 minutes after the send; ") || !strings.Contains(got, "kept without its guests") {
		t.Errorf("the activity says %q, want why the email did not leave, and that the meeting was kept without its guests", got)
	}
}

// webTitle renames the meeting to "Mine now" in Proton's web app.
func (a *inviteRig) webTitle(t *testing.T) {
	t.Helper()
	body := strings.Replace(string(newEvent(meetUID, "Mine now")), "SUMMARY:", "ORGANIZER:mailto:"+answerMe+"\r\nSUMMARY:", 1)
	a.webPut(t, meetUID, []byte(body))
}

// A run taken up while Proton cannot be reached decides nothing: it is tried
// again, later each time, and then does all it had to. Only the end of the
// meeting makes it give up.
func TestInviteTakenUpWithoutProton(t *testing.T) {
	t.Parallel()
	create := func(*testing.T, *inviteRig) string { return newMeeting(bob, dora) }
	change := func(t *testing.T, a *inviteRig) string {
		return adding(titled(dropping(t, a.body(t), bob)), sent(dora))
	}
	isDraftRead := func(req *http.Request) bool {
		return req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/mail/v4/messages/")
	}
	all, made := []string{"cancel:" + bob, "update:" + cat, "request:" + dora}, []string{"request:" + bob + "," + dora}
	for _, tc := range []struct {
		name   string
		body   func(*testing.T, *inviteRig) string
		nth    int
		at     func(*http.Request) bool // where pcb dies
		down   func(*inviteRig, *http.Request) bool
		status int
		before []string // sent when pcb dies
		emails []string // in the end
	}{
		{"before the first draft, no lookups", change, 0, isDraft, onlyReq(isLookup), 500, nil, all},
		{"before the second draft, no lookups", change, 1, isDraft, onlyReq(isLookup), 500, all[:1], all},
		{"before the second draft, no drafts", change, 1, isDraft, onlyReq(isDraft), 429, all[:1], all},
		{"before the second draft, no calendar", change, 1, isDraft, func(a *inviteRig, req *http.Request) bool { return a.isReadBack(req) }, 500, all[:1], all},
		{"before the second draft, a human verification", change, 1, isDraft, onlyReq(isDraft), http.StatusUnprocessableEntity, all[:1], all},
		{"before the second attachment, its draft unread", change, 1, isAttachment, onlyReq(isDraftRead), 500, all[:1], all},
		{"before the second draft, no attachments", change, 1, isDraft, onlyReq(isAttachment), 500, all[:1], all},
		{"a new meeting, before the draft, no lookups", create, 0, isDraft, onlyReq(isLookup), 429, nil, made},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := inviteOptions{seed: withDora, guests: []string{bob, cat}}
			if len(tc.emails) == 1 {
				o.guests = nil
			}
			a := newInviteRig(t, o)
			a.dies(t, tc.body(t, a), tc.nth, tc.at)
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				switch {
				case !tc.down(a, req):
					return nil, nil
				case tc.status == http.StatusUnprocessableEntity:
					return protonSays(req, tc.status, api.CodeHumanVerification), nil
				}
				return protonSays(req, tc.status, 0), nil
			})
			for _, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour} {
				if err := a.takeUp(t); err == nil {
					t.Error("taken up without Proton: no error, so what takes it up believes it over")
				}
				log := a.runs(t)
				if len(log.Runs) != 1 || log.Runs[0].NextTry.Sub(a.clk.Now()) != wait {
					t.Fatalf("the journal holds %+v, want the run, to be tried again in %s", log.Runs, wait)
				}
				if got := a.untold(t); len(got) != 0 {
					t.Errorf("not told %v, want nothing decided", got)
				}
				a.clk.advance(wait)
			}
			if got := a.emails(); !slices.Equal(got, tc.before) {
				t.Errorf("sent %v without Proton, want %v", got, tc.before)
			}
			a.hook(nil, nil)
			if err := a.takeUp(t); err != nil {
				t.Errorf("taken up: %v", err)
			}
			a.wantSettled(t)
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want %v", got, tc.emails)
			}
			if len(tc.emails) == 1 {
				a.wantGuests(t, bob, dora)
			} else {
				a.wantGuests(t, cat, dora)
			}
			if got := a.untold(t); len(got) != 0 {
				t.Errorf("not told %v, want nobody", got)
			}
		})
	}
	t.Run("until the meeting is over", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob, cat}})
		a.dies(t, change(t, a), 1, isDraft)
		a.clk.advance(time.Unix(base, 0).Add(48 * time.Hour).Sub(a.clk.Now()))
		if err := a.takeUp(t); err != nil { // Proton answers: still nobody is told of a meeting that is over
			t.Errorf("taken up: %v", err)
		}
		a.wantSettled(t)
		if got := a.emails(); !slices.Equal(got, all[:1]) {
			t.Errorf("sent %v, want %v", got, all[:1])
		}
		if h := a.wantGuests(t, cat); h.value("SUMMARY") != "Planning v2" {
			t.Errorf("Proton holds %q, want what bob was told of written", h.value("SUMMARY"))
		}
	})
}

// Proton may have made a draft without saying so. A run taken up tries again all
// the same, so that a short outage drops nobody, and gives up at the fourth such
// answer: no more drafts than that are left in Proton Mail, whatever the emails
// left. The tries that asked for no draft do not count.
func TestInviteTakenUpWithDraftsUnanswered(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(*http.Request) (*http.Response, error){
		"a server error": func(req *http.Request) (*http.Response, error) {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		},
		"a timeout": func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded },
		"an unreadable success": func(req *http.Request) (*http.Response, error) {
			res := protonSays(req, http.StatusOK, 1000)
			res.Body = io.NopCloser(strings.NewReader(`{"Code":1000,"Message":"not a message"}`))
			return res, nil
		},
	} {
		for how, tc := range map[string]struct{ offline, tries int }{
			"once": {0, 1}, "for good": {0, 4}, "once, after three tries without a session": {3, 1}, "for good, after three tries without a session": {3, 4},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob, cat}})
				a.dies(t, adding(titled(dropping(t, a.body(t), bob)), sent(dora)), 1, isDraft)
				drafts := 0
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					if !isDraft(req) {
						return nil, nil
					}
					drafts++
					return answer(req)
				})
				fails := func(want int) {
					t.Helper()
					if err := a.takeUp(t); err == nil {
						t.Fatal("no error, want the outage")
					}
					log := a.runs(t)
					if len(log.Runs) != 1 || len(log.NotTold) != 0 || drafts != want {
						t.Fatalf("%d runs, not told %v, %d drafts asked for; want the run kept, nothing decided and %d drafts", len(log.Runs), log.NotTold, drafts, want)
					}
					a.clk.advance(log.Runs[0].NextTry.Sub(a.clk.Now()))
				}
				ready := a.loadState(t)
				ended := ready
				ended.Phase = store.PhaseNeedsLogin
				if err := store.SaveState(a.dirs.State, ended); err != nil {
					t.Fatal(err)
				}
				for range tc.offline {
					fails(0)
				}
				if err := store.SaveState(a.dirs.State, ready); err != nil {
					t.Fatal(err)
				}
				for i := range min(tc.tries, 3) {
					fails(i + 1)
				}
				untold, emails, guests := []string(nil), []string{"cancel:" + bob, "update:" + cat, "request:" + dora}, []string{cat, dora}
				if tc.tries == 4 {
					untold, emails, guests = []string{cat, "+" + dora}, emails[:1], guests[:1]
				} else {
					a.hook(nil, nil)
				}
				if err := a.takeUp(t); err != nil {
					t.Errorf("the last try: %v", err)
				}
				a.wantSettled(t)
				if drafts != tc.tries {
					t.Errorf("%d drafts asked for during the outage, want %d", drafts, tc.tries)
				}
				if got := a.emails(); !slices.Equal(got, emails) {
					t.Errorf("sent %v, want %v", got, emails)
				}
				if got := a.untold(t); !slices.Equal(got, untold) {
					t.Errorf("not told %v, want %v", got, untold)
				}
				a.wantGuests(t, guests...)
			})
		}
	}
}

// The session fails once the guest of a recorded draft is looked up: the draft
// is still there, and the next try sends that one.
func TestInviteTakenUpKeepsItsDraft(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
	a.dies(t, titled(dropping(t, a.body(t), bob)), 1, isAttachment)
	draft := a.runs(t).Runs[0].Emails[1].DraftID
	if draft == "" {
		t.Fatal("precondition: the second email has no draft recorded")
	}
	ready := a.loadState(t)
	ended := ready
	ended.Phase = store.PhaseNeedsLogin
	drafts, gone := 0, false
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) && !gone {
			gone = true
			if err := store.SaveState(a.dirs.State, ended); err != nil {
				t.Error(err)
			}
		}
		if isDraft(req) {
			drafts++
		}
		return nil, nil
	})
	err := a.takeUp(t)
	if !gone {
		t.Fatal("precondition: no guest was looked up")
	}
	if err := store.SaveState(a.dirs.State, ready); err != nil {
		t.Fatal(err)
	}
	if err == nil {
		t.Error("taken up without a session: no error")
	}
	if log := a.runs(t); len(log.Runs) != 1 || log.Runs[0].Emails[1].DraftID != draft {
		t.Errorf("the journal no longer names the draft: %d runs", len(log.Runs))
	}
	if err := a.takeUp(t); err != nil {
		t.Errorf("taken up: %v", err)
	}
	a.wantSettled(t)
	if drafts != 0 {
		t.Errorf("%d drafts made, want the recorded one sent", drafts)
	}
	if got, want := a.emails(), []string{"cancel:" + bob, "update:" + cat}; !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// An occurrence of the new series was edited in Proton before the email turned
// out not to have left: that is a row the run did not make, and the whole
// meeting stays, its series with it.
func TestInviteUndoKeepsAnEditedOccurrence(t *testing.T) {
	t.Parallel()
	weekly := strings.Replace(newMeeting(bob), "SUMMARY:", "RRULE:FREQ=WEEKLY;COUNT=5\r\nSUMMARY:", 1)
	for name, begin := range map[string]func(*testing.T, *inviteRig){
		"its email unknown": func(t *testing.T, a *inviteRig) {
			a.hook(answersTo(map[int]sendFunc{0: unsent}), nil)
			wantAnswer(t, a.save(t, weekly), http.StatusGatewayTimeout, "invitation-outcome-unknown")
			a.hook(nil, nil)
		},
		"before its draft": func(t *testing.T, a *inviteRig) { a.dies(t, weekly, 0, isDraft) },
		"its create's answer lost": func(t *testing.T, a *inviteRig) {
			a.crashing(0, true, a.isSync)
			defer a.hook(nil, nil)
			defer func() { _ = recover() }()
			a.save(t, weekly)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{})
			begin(t, a)
			rows := a.proton(t, meetUID)
			if len(rows) != 1 {
				t.Fatalf("precondition: Proton holds %d rows, want the series", len(rows))
			}
			rid := base + 7*24*3600
			a.f.AddEvent(a.cal, protontest.Event{UID: meetUID, Start: rid + 3600, End: rid + 7200, RecurrenceID: &rid})
			a.clk.advance(mail.SendGrace + time.Second)
			err := a.takeUp(t)
			wantRefusalCode(t, err, service.RefuseInvitationNotSent)
			if err != nil && !strings.Contains(err.Error(), "kept without") {
				t.Errorf("refused with %v, want that the meeting was kept", err)
			}
			a.wantSettled(t)
			if got := a.emails(); len(got) != 0 {
				t.Errorf("sent %v, want nothing", got)
			}
			if now := a.proton(t, meetUID); len(now) != 2 || !slices.ContainsFunc(now, func(r events.Row) bool { return r.ID == rows[0].ID }) {
				t.Errorf("Proton holds %d rows, want the series and its edited occurrence", len(now))
			}
			if got := a.lastDetail(t); !strings.Contains(got, "kept without its guests") {
				t.Errorf("the activity says %q, want that the meeting was kept without its guests", got)
			}
		})
	}
}

// The created row does not read back as sent. Proton changed a field that is
// not signed: it is the run's all the same, and goes. Somebody edited it: it
// stays, and the client and the activity are told so.
func TestInviteUnconfirmedCreate(t *testing.T) {
	t.Parallel()
	t.Run("other notifications", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{})
		a.rewriteReadBack(t, func(row map[string]any) {
			row["Notifications"] = []any{map[string]any{"Type": 1, "Trigger": "-PT9M"}}
		})
		rec := a.save(t, newMeeting(bob))
		a.tr.set(a.roundTrip)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("answered %d, want 503", rec.Code)
		}
		if rows := a.proton(t, meetUID); len(rows) != 0 {
			t.Errorf("Proton holds %d rows, want none: nobody was told", len(rows))
		}
		a.wantSettled(t)
	})
	t.Run("edited meanwhile", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{})
		created, edited := false, false
		a.hook(nil, func(req *http.Request) (*http.Response, error) {
			switch {
			case a.isSync(req):
				created = true
			case created && !edited && a.isReadBack(req):
				edited = true
				a.webTitle(t)
			}
			return nil, nil
		})
		wantAnswer(t, a.save(t, newMeeting(bob)), http.StatusBadGateway, "invitation-not-sent")
		a.hook(nil, nil)
		if h := a.wantGuests(t); h.value("SUMMARY") != "Mine now" {
			t.Errorf("Proton holds %q, want the edit", h.value("SUMMARY"))
		}
		a.wantSettled(t)
		if len(a.answerLog(t).Activity) == 0 || !strings.Contains(a.lastDetail(t), "kept without its guests") {
			t.Errorf("the activity holds %+v, want that the meeting was kept without its guests", a.answerLog(t).Activity)
		}
	})
}

// An invitation turns out not to have left once the meeting is written with its
// guest, and pcb dies before it takes the guest off: the next try does.
func TestInviteLateRefusalSurvivesACrash(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob}})
	a.hook(answersTo(map[int]sendFunc{1: unsent}), nil)
	wantAnswer(t, a.save(t, adding(titled(a.body(t)), sent(dora))), http.StatusNoContent, "")
	a.wantGuests(t, bob, dora)
	a.clk.advance(mail.SendGrace + time.Second)
	a.crashing(0, false, a.isSync)
	a.journalFails(true, "told")
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("pcb did not die")
			}
		}()
		_ = a.svc.ResumeInvite(t.Context(), a.cal, meetUID)
	}()
	a.hook(nil, nil)
	if err := a.takeUp(t); err != nil {
		t.Errorf("taken up: %v", err)
	}
	a.wantSettled(t)
	a.wantGuests(t, bob)
	if got := a.untold(t); !slices.Equal(got, []string{"+" + dora}) {
		t.Errorf("not told %v, want dora, as not invited", got)
	}
}

func onlyReq(is func(*http.Request) bool) func(*inviteRig, *http.Request) bool {
	return func(_ *inviteRig, req *http.Request) bool { return is(req) }
}

// Every change of what is served for a meeting reaches a client that syncs: the
// token moves, and the change set names it with the ETag the server now asks
// for. With invites off, tokens and ETags are those of before.
func TestNotToldMovesTheSyncToken(t *testing.T) {
	t.Parallel()
	account := func(t *testing.T) context.Context { return service.WithAccountURL(t.Context()) }
	token := func(t *testing.T, a *inviteRig) string {
		t.Helper()
		cs, err := a.svc.Changes(account(t), a.cal, "")
		if err != nil {
			t.Fatal(err)
		}
		return cs.Token
	}
	// reported: since is out of date, and what changed since is the meeting,
	// under the ETag it is served with.
	reported := func(t *testing.T, a *inviteRig, since string) {
		t.Helper()
		cs, err := a.svc.Changes(account(t), a.cal, since)
		if err != nil {
			t.Fatal(err)
		}
		etag := a.do(t.Context(), http.MethodGet, a.url(), nil).Header().Get("ETag")
		if cs.Token == since || !slices.ContainsFunc(cs.Changed, func(o service.ObjectInfo) bool { return o.UID == meetUID && o.ETag == etag }) {
			t.Errorf("synced from %s: token %s, %+v; want another token, and the meeting under %s", since, cs.Token, cs.Changed, etag)
		}
		if again, err := a.svc.Changes(account(t), a.cal, cs.Token); err != nil || again.Token != cs.Token || len(again.Changed) != 0 {
			t.Errorf("synced again: %+v, %v; want nothing new", again, err)
		}
	}
	ctag := func(t *testing.T, a *inviteRig) string { return a.served(t, account(t), a.cal).ctag }

	t.Run("an update that turns out not to have left", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
		a.hook(answersTo(map[int]sendFunc{1: unsent}), nil)
		wantAnswer(t, a.save(t, titled(dropping(t, a.body(t), cat))), http.StatusNoContent, "")
		a.hook(nil, nil)
		since, was := token(t, a), ctag(t, a)
		a.clk.advance(mail.SendGrace + time.Second)
		if err := a.takeUp(t); err != nil {
			t.Fatal(err)
		}
		if got := a.untold(t); !slices.Equal(got, []string{bob}) {
			t.Fatalf("precondition: not told %v, want bob", got)
		}
		reported(t, a, since)
		if ctag(t, a) == was {
			t.Error("the CTag did not change")
		}
	})
	t.Run("told, and over by its date", func(t *testing.T) {
		t.Parallel()
		for _, clear := range []func(*testing.T, *inviteRig){
			func(t *testing.T, a *inviteRig) {
				a.record(t, func(l *store.InviteLog) { l.NotTold = nil })
			},
			func(_ *testing.T, a *inviteRig) {
				a.clk.advance(time.Unix(base, 0).Add(48 * time.Hour).Sub(a.clk.Now()))
			},
		} {
			a := missed(t)
			since := token(t, a)
			clear(t, a)
			reported(t, a, since)
		}
	})
	t.Run("a guest dropped, no row written", func(t *testing.T) {
		t.Parallel()
		a := missed(t)
		// The client may have synced before bob was found not told, and saves
		// without a precondition: once he is told, the ETag is the one it knows.
		untold := a.runs(t).NotTold
		a.record(t, func(l *store.InviteLog) { l.NotTold = nil })
		since := token(t, a)
		a.record(t, func(l *store.InviteLog) { l.NotTold = untold })
		seen, writes := token(t, a), len(a.order())
		a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
		wantAnswer(t, a.save(t, adding(a.body(t), sent(dora))), http.StatusNoContent, "")
		if o := a.order()[writes:]; !slices.Equal(o, []string{"send", "send"}) {
			t.Fatalf("precondition: writes %v, want the emails alone", o)
		}
		for _, from := range []string{seen, since} {
			reported(t, a, from)
		}
	})
	t.Run("invites off", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{bob}})
		setInvites(t, a.env, true, false)
		before := a.served(t, account(t), a.cal)
		a.record(t, func(l *store.InviteLog) {
			l.NotTold = []store.NotTold{{CalendarID: a.cal, UID: meetUID, Title: "Planning", Email: bob, Since: a.clk.Now()}}
		})
		if got := a.served(t, account(t), a.cal); !got.equal(before) {
			t.Errorf("served %+v, want as before %+v", got, before)
		}
		setInvites(t, a.env, true, true)
		if got := a.served(t, t.Context(), a.cal); got.token != a.compatToken(t) {
			t.Errorf("the compatibility URLs' token %s changes with the journal", got.token)
		}
	})
}

// compatToken is the compatibility URLs' token with nobody in the journal.
func (a *inviteRig) compatToken(t *testing.T) string {
	t.Helper()
	log := a.runs(t)
	a.record(t, func(l *store.InviteLog) { l.NotTold = nil })
	token := a.served(t, t.Context(), a.cal).token
	a.record(t, func(l *store.InviteLog) { *l = log })
	return token
}

// The records of a save share a budget (ruling R29): past it, one that must wait
// for the journal's lock fails at once, and the save with it.
func TestInviteRecordsShareABudget(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	body := titled(a.body(t))
	a.svc.SetInviteRecords(0)
	unlock, err := filelock.Lock(context.Background(), filepath.Join(a.dirs.State, "invites.lock"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec := a.save(t, body)
	spent := time.Since(start)
	unlock()
	if rec.Code < 500 || spent >= 10*time.Second { // a record's own limit
		t.Errorf("answered %d after %s, want a failure without a wait", rec.Code, spent)
	}
	a.wantNothing(t)
	// A free file is written whatever is left.
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	a.wantSettled(t)
}
