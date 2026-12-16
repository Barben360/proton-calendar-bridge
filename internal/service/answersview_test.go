package service_test

// What an account's answers look like from outside: Health.Answers (which
// the alerts come from), the activity in words (AnswersView) and what a
// stranger's title may do to either.

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

func (a *answerRig) view(t *testing.T) service.AnswersView {
	t.Helper()
	v, err := a.svc.AnswersView(t.Context())
	if err != nil {
		t.Fatalf("AnswersView: %v", err)
	}
	return v
}

func (a *answerRig) pending(t *testing.T) []service.PendingAnswer {
	t.Helper()
	h, err := a.svc.Health(t.Context())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	return h.Answers
}

func texts(v service.AnswersView) []string {
	var out []string
	for _, e := range v.Activity {
		out = append(out, e.Text)
	}
	return out
}

func wantTexts(t *testing.T, v service.AnswersView, want ...string) {
	t.Helper()
	got := texts(v)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("activity, newest first:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The organizer's title may be of any length: the activity and the unfinished
// answers, which are served whole, keep the start of it.
func TestAnswersViewKeepsTheStartOfATitle(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 100_000)
	a := newAnswerRig(t, seedInvitation(nil, func(e *protontest.Event) { e.Card = strings.Replace(e.Card, "Board review", long, 1) }))
	a.pendingStatus(t, nil)
	want := strings.Repeat("é", 300) + "…"
	if p := a.pending(t); len(p) != 1 || p[0].Title != want {
		t.Errorf("unfinished answers: %d, want one whose title is cut at 300 characters", len(p))
	}
	log := a.answerLog(t).Activity
	if len(log) != 2 {
		t.Fatalf("%d lines of activity, want 2", len(log))
	}
	for _, e := range log {
		if e.Title != want || e.Counterparty != answerBoss {
			t.Errorf("%s: a title of %d bytes, to %q; want it cut at 300 characters, to %s", e.Kind, len(e.Title), e.Counterparty, answerBoss)
		}
	}
}

// An answer whose status Proton refuses is pending (its email left); the
// activity says so, newest first, and all of it ends once Proton holds it.
func TestAnswersViewFollowsAnAnswerToItsEnd(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	if v := a.view(t); !v.On || len(v.Activity) != 0 || v.Activity == nil || len(a.pending(t)) != 0 {
		t.Fatalf("before any answer: %+v, pending %+v", v, a.pending(t))
	}
	a.pendingStatus(t, nil)
	pending := a.pending(t)
	if len(pending) != 1 || pending[0].Stage != service.StageNotRecorded || pending[0].Title != "Board review" || pending[0].Counterparty != answerBoss ||
		pending[0].NoReply || !pending[0].Since.Equal(a.clk.Now()) || !pending[0].NextTry.Equal(a.clk.Now().Add(30*time.Second)) {
		t.Fatalf("pending = %+v, want one not-recorded answer to %s", pending, answerBoss)
	}
	wantTexts(t, a.view(t),
		`Board review: "accepted" sent to `+answerBoss+`; pcb could not record it in Proton yet (Proton answered HTTP 503, code 0)`,
		`Board review: "accepted" sent to `+answerBoss)
	if v := a.view(t); v.Activity[0].Kind != "status-pending" || v.Activity[1].Kind != "reply-sent" || v.Activity[0].Title != "Board review" ||
		v.Activity[0].Counterparty != answerBoss || v.From == "" {
		t.Errorf("view = %+v", v)
	}

	a.hook(nil, nil)
	a.after(t, 30*time.Second)
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v once recorded, want none", p)
	}
	wantTexts(t, a.view(t),
		`Board review: "accepted" recorded in Proton`,
		`Board review: "accepted" sent to `+answerBoss+`; pcb could not record it in Proton yet (Proton answered HTTP 503, code 0)`,
		`Board review: "accepted" sent to `+answerBoss)
}

// A send nobody answered is outcome-unknown, in the activity as in
// Health.Answers, and it says the email only "may have been" sent.
func TestAnswersViewOutcomeUnknown(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.svc.SetAnswerSendBudget(3 * time.Second)
	var hold *protontest.Hold
	a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		hold = a.f.HoldNextLost(http.MethodPost, req.URL.Path)
		return send()
	}, nil)
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusGatewayTimeout, "reply-outcome-unknown")
	a.untilIdle(t, 30*time.Second)
	if p := a.pending(t); len(p) != 1 || p[0].Stage != service.StageOutcomeUnknown || p[0].Title != "Board review" || p[0].NoReply {
		t.Fatalf("pending = %+v, want one outcome-unknown answer", p)
	}
	wantTexts(t, a.view(t), `Board review: "accepted" may have been sent to `+answerBoss+` (the reply's draft still reads unsent: the send may yet complete)`)
	hold.Release()
	await(t, hold.Done(), "the late send")
	a.after(t, 30*time.Second)
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v once resolved, want none", p)
	}
}

// An answer that sends no email never says one was sent, nor does its alert
// data: only that pcb could not record the answer yet.
func TestAnswersViewNoReplyNeverSaysSent(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, failing(http.StatusServiceUnavailable, isStatus))
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "PARTSTAT=ACCEPTED:mailto:"+answerMe, "SCHEDULE-AGENT=CLIENT;PARTSTAT=ACCEPTED:mailto:"+answerMe)
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if p := a.pending(t); len(p) != 1 || p[0].Stage != service.StageNotRecorded || !p[0].NoReply {
		t.Fatalf("pending = %+v, want one not-recorded answer with no reply", p)
	}
	wantTexts(t, a.view(t), `Board review: pcb could not record "accepted" in Proton yet (Proton answered HTTP 503, code 0)`)
	a.hook(nil, nil)
	a.after(t, 30*time.Second)
	wantTexts(t, a.view(t),
		`Board review: "accepted" recorded in Proton`,
		`Board review: pcb could not record "accepted" in Proton yet (Proton answered HTTP 503, code 0)`)
}

// An answer given up says what became of its email, in the activity.
func TestAnswersViewDropped(t *testing.T) {
	t.Parallel()
	a, _ := testRetryDropped(t, "the event has ended", func(_ *testing.T, a *answerRig, _ string) {
		a.clk.advance(time.Unix(base+3600, 0).Sub(a.clk.Now()) - 30*time.Second)
	})
	v := a.view(t)
	if len(v.Activity) != 3 || v.Activity[0].Text != `Board review: "accepted" dropped: the event has ended; the reply had left` {
		t.Fatalf("activity = %v", texts(v))
	}
}

// An answer that did not leave says it was not sent, and why.
func TestAnswersViewReplyNotSent(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, failing(http.StatusUnprocessableEntity, func(req *http.Request) bool {
		return req.Method == http.MethodPost && req.URL.Path == "/mail/v4/messages"
	}))
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusBadGateway, "reply-not-sent")
	wantTexts(t, a.view(t), `Board review: "accepted" not sent to `+answerBoss+` (Proton answered HTTP 422, code 0)`)
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v for an answer that ended", p)
	}
}

// An answer at "sent" whose row already holds its status has only reminders
// or exception rows left: it is no alert. One whose row does not is.
func TestHealthAnswersNeedsTheStatusNotRecorded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		step     store.AnswerStep
		previous int
		want     string // the stage, "" for no alert
	}{
		{"sent, status not at Proton", store.StepSent, events.StatusNeedsAction, service.StageNotRecorded},
		{"sent, status at Proton", store.StepSent, events.StatusAccepted, ""},
		{"sending", store.StepSending, events.StatusNeedsAction, service.StageOutcomeUnknown},
		{"drafted", store.StepDrafted, events.StatusNeedsAction, ""},
		{"prepared", store.StepPrepared, events.StatusNeedsAction, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil))
			a.pendingIntent(t, tc.step)
			if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { log.Intents[0].Previous = tc.previous; return nil }); err != nil {
				t.Fatal(err)
			}
			got := a.pending(t)
			switch {
			case tc.want == "" && len(got) != 0, tc.want != "" && (len(got) != 1 || got[0].Stage != tc.want):
				t.Errorf("pending = %+v, want stage %q", got, tc.want)
			}
		})
	}
}

// A sealed log nothing can read is an error, never an empty activity.
func TestAnswersViewUnreadableLog(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	if err := os.WriteFile(a.answers().Path, []byte("not a sealed store"), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := a.svc.AnswersView(t.Context())
	if err == nil || exitcode.From(err) == exitcode.OK || len(v.Activity) != 0 {
		t.Fatalf("AnswersView = %+v, %v; want an error", v, err)
	}
	if h, err := a.svc.Health(t.Context()); err != nil || len(h.Answers) != 0 {
		t.Errorf("Health with an unreadable log = %+v, %v; want it to go on, with no answers", h.Answers, err)
	}
}

// The words of each kind of entry, for every state its fields can be in:
// an email or none, a status Proton holds, does not hold or that pcb could
// not check, and an entry written before the answer and the status were kept.
// A stranger's words are shown on one line, with nothing that changes the
// direction of the text. That each kind of entry is true of what really
// happened is shown by the end-to-end tests of this file, which read the
// words of entries the service wrote.
func TestActivityText(t *testing.T) {
	t.Parallel()
	at := func(kind store.ActivityKind, mod func(*store.ActivityEntry)) store.ActivityEntry {
		e := store.ActivityEntry{At: time.Unix(0, 0), Kind: kind, Title: "Kickoff", Counterparty: "bob@partner.org", Answer: "accepted", Emailed: true}
		if mod != nil {
			mod(&e)
		}
		return e
	}
	older := func(e *store.ActivityEntry) { e.Answer, e.Emailed = "", false } // written before both were kept
	noMail := func(e *store.ActivityEntry) { e.Emailed = false }
	held := func(h store.StatusHeld) func(*store.ActivityEntry) {
		return func(e *store.ActivityEntry) { e.Held = h }
	}
	detail := func(d string) func(*store.ActivityEntry) { return func(e *store.ActivityEntry) { e.Detail = d } }
	both := func(fs ...func(*store.ActivityEntry)) func(*store.ActivityEntry) {
		return func(e *store.ActivityEntry) {
			for _, f := range fs {
				f(e)
			}
		}
	}
	for _, tc := range []struct {
		name string
		e    store.ActivityEntry
		want string
	}{
		{"sent", at(store.ActivityReplySent, nil), `Kickoff: "accepted" sent to bob@partner.org`},
		{"sent, older", at(store.ActivityReplySent, older), `Kickoff: reply sent to bob@partner.org`},
		{"not sent", at(store.ActivityReplyNotSent, detail("Proton answered HTTP 500, code 0")), `Kickoff: "accepted" not sent to bob@partner.org (Proton answered HTTP 500, code 0)`},
		{"not sent, draft left", at(store.ActivityReplyNotSent, detail("pcb could not complete it: see its log; its draft is still in Proton Mail")),
			`Kickoff: "accepted" not sent to bob@partner.org (pcb could not complete it: see its log; its draft is still in Proton Mail)`},
		{"not sent, older", at(store.ActivityReplyNotSent, both(older, detail("pcb could not complete it: see its log"))), `Kickoff: reply not sent to bob@partner.org (pcb could not complete it: see its log)`},
		{"not recorded, no email to send", at(store.ActivityReplyNotSent, both(noMail, detail("pcb could not complete it: see its log"))), `Kickoff: "accepted" was not recorded (pcb could not complete it: see its log)`},
		{"outcome unknown", at(store.ActivityReplyOutcomeUnknown, detail("Proton gave no usable answer")), `Kickoff: "accepted" may have been sent to bob@partner.org (Proton gave no usable answer)`},
		{"pending, status not recorded, emailed", at(store.ActivityStatusPending, both(held(store.HeldNo), detail("Proton answered HTTP 503, code 0"))),
			`Kickoff: "accepted" sent to bob@partner.org; pcb could not record it in Proton yet (Proton answered HTTP 503, code 0)`},
		{"pending, status not recorded, no email", at(store.ActivityStatusPending, both(noMail, held(store.HeldNo), detail("Proton gave no usable answer"))),
			`Kickoff: pcb could not record "accepted" in Proton yet (Proton gave no usable answer)`},
		{"pending, status recorded, emailed", at(store.ActivityStatusPending, both(held(store.HeldYes), detail("Proton answered HTTP 503, code 0"))),
			`Kickoff: "accepted" sent to bob@partner.org and recorded in Proton; its reminders or single dates are not yet (Proton answered HTTP 503, code 0)`},
		{"pending, status recorded, no email", at(store.ActivityStatusPending, both(noMail, held(store.HeldYes), detail("Proton answered HTTP 503, code 0"))),
			`Kickoff: "accepted" recorded in Proton; its reminders or single dates are not yet (Proton answered HTTP 503, code 0)`},
		{"pending, status not known, emailed", at(store.ActivityStatusPending, both(held(store.HeldUnknown), detail("Proton could not be read back to check it"))),
			`Kickoff: "accepted" sent to bob@partner.org; pcb could not check that Proton holds it (Proton could not be read back to check it)`},
		{"pending, status not known, no email", at(store.ActivityStatusPending, both(noMail, held(store.HeldUnknown), detail("Proton could not be read back to check it"))),
			`Kickoff: pcb could not check that Proton holds "accepted" (Proton could not be read back to check it)`},
		{"pending, older (cannot tell)", at(store.ActivityStatusPending, both(older, detail("Proton gave no usable answer"))), `Kickoff: the answer is not fully recorded yet (Proton gave no usable answer)`},
		{"pending, answer but no status kept", at(store.ActivityStatusPending, both(held(""), detail("Proton gave no usable answer"))), `Kickoff: the answer is not fully recorded yet (Proton gave no usable answer)`},
		{"recorded", at(store.ActivityStatusRecorded, nil), `Kickoff: "accepted" recorded in Proton`},
		{"recorded, reminders refused", at(store.ActivityStatusRecorded, detail("Proton refused the reminders: Proton answered HTTP 422, code 2001")),
			`Kickoff: "accepted" recorded in Proton; Proton refused the reminders: Proton answered HTTP 422, code 2001`},
		{"recorded, older", at(store.ActivityStatusRecorded, older), `Kickoff: the answer recorded in Proton`},
		{"dropped", at(store.ActivityAnswerDropped, both(held(store.HeldNo), detail("the event has ended; the reply had left"))), `Kickoff: "accepted" dropped: the event has ended; the reply had left`},
		{"dropped, status unknown", at(store.ActivityAnswerDropped, both(held(store.HeldUnknown), detail("the event has ended; the reply had left"))),
			`Kickoff: "accepted" dropped, and pcb could not tell whether Proton kept it: the event has ended; the reply had left`},
		{"dropped, status recorded", at(store.ActivityAnswerDropped, both(held(store.HeldYes), detail("answering invitations was turned off; the reply had left"))),
			`Kickoff: "accepted" recorded in Proton; anything still waiting was dropped: answering invitations was turned off; the reply had left`},
		{"dropped, no email", at(store.ActivityAnswerDropped, both(noMail, held(store.HeldNo), detail("answering invitations was turned off; no reply was sent"))),
			`Kickoff: "accepted" dropped: answering invitations was turned off; no reply was sent`},
		{"dropped, older", at(store.ActivityAnswerDropped, both(older, detail("the invitation is gone; no reply was sent"))), `Kickoff: the answer dropped: the invitation is gone; no reply was sent`},
		{"dropped, older entry that kept the answer but not the status", at(store.ActivityAnswerDropped, both(held(""), detail("the invitation is gone; no reply was sent"))),
			`Kickoff: "accepted" dropped: the invitation is gone; no reply was sent`},
		{"alias added", at(store.ActivityAliasAdded, older), "Kickoff: Added from your alias"},
		{"alias updated", at(store.ActivityAliasUpdated, older), "Kickoff: Updated by the organizer"},
		{"alias cancelled", at(store.ActivityAliasCancelled, older), "Kickoff: Cancelled by the organizer"},
		{"alias ignored", at(store.ActivityAliasIgnored, both(older, detail("the event\nis over"))), "Kickoff: Ignored: the event is over"},
		{"no counterparty", at(store.ActivityReplySent, func(e *store.ActivityEntry) { e.Counterparty = "" }), `Kickoff: "accepted" sent`},
		{"no title", at(store.ActivityReplySent, func(e *store.ActivityEntry) { e.Title = "" }), `(no title): "accepted" sent to bob@partner.org`},
		{"hostile title", at(store.ActivityReplySent, func(e *store.ActivityEntry) { e.Title = "Kick\noff\u202e\x1b[2J\u0085now" }), `Kick off[2J now: "accepted" sent to bob@partner.org`},
		{"hostile address", at(store.ActivityReplySent, func(e *store.ActivityEntry) { e.Counterparty = "bob@partner.org\r\nX: y\u2067" }), `Kickoff: "accepted" sent to bob@partner.org X: y`},
		{"long title", at(store.ActivityReplySent, func(e *store.ActivityEntry) { e.Title = strings.Repeat("x", 81) }), strings.Repeat("x", 80) + `…: "accepted" sent to bob@partner.org`},
	} {
		got := service.ActivityText(tc.e)
		if got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
		if strings.ContainsAny(got, "\r\n\t\x1b\u0085\u202e\u2067") {
			t.Errorf("%s: %q holds a line break, a control or a direction character", tc.name, got)
		}
	}
}

// Whatever is stored, the activity of an older answers.sealed (entries with
// no answer) reads well through the view.
func TestAnswersViewOlderEntries(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error {
		log.Activity = append(log.Activity,
			store.ActivityEntry{At: a.clk.Now().Add(-2 * time.Hour), Kind: store.ActivityReplySent, Title: "Old one", Counterparty: answerBoss},
			store.ActivityEntry{At: a.clk.Now().Add(-time.Hour), Kind: store.ActivityStatusPending, Title: "Old one", Counterparty: answerBoss, Detail: "Proton gave no usable answer"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTexts(t, a.view(t),
		`Old one: the answer is not fully recorded yet (Proton gave no usable answer)`,
		`Old one: reply sent to `+answerBoss)
}

// reminders is the PUT of an acceptance that changes the reminder too.
func (a *answerRig) reminders(t *testing.T) []byte {
	t.Helper()
	return edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
}

// The status landed and the reminders did not: Proton holds the answer, and
// the activity says only the rest waits.
func TestAnswersViewStatusHeldRemindersWaiting(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
	wantAnswer(t, a.putDAV(t, a.reminders(t)), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if st := a.statuses(); len(st) != 1 || st[0] != events.StatusAccepted {
		t.Fatalf("precondition: statuses %v, want accepted", st)
	}
	wantTexts(t, a.view(t),
		`Board review: "accepted" sent to `+answerBoss+` and recorded in Proton; its reminders or single dates are not yet (Proton answered HTTP 503, code 0)`,
		`Board review: "accepted" sent to `+answerBoss)
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v, want no alert for an answer Proton holds", p)
	}
}

// Proton acknowledged the status and the rows could not be read back: pcb
// does not know, and says so.
func TestAnswersViewStatusNotKnown(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, a.cutReadBack())
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	wantTexts(t, a.view(t),
		`Board review: "accepted" sent to `+answerBoss+`; pcb could not check that Proton holds it (Proton could not be read back to check it)`,
		`Board review: "accepted" sent to `+answerBoss)
}

// pcb stopped before the email; the same answer was then given in Proton's
// web app, so no email is sent; the reminders then fail. The status is held
// and nothing was emailed.
func TestAnswersViewAnsweredElsewhereThenRemindersFail(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.killedOn(t, a.reminders(t), false, isUpload)
	a.elsewhere(t, id, events.StatusAccepted)
	a.reopen(t)
	a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
	a.mu.Lock()
	a.writes = nil
	a.mu.Unlock()
	a.wire()
	a.run(t)
	a.idle(t)
	if n := len(a.f.SentMail()); n != 0 {
		t.Fatalf("%d emails, want none", n)
	}
	wantTexts(t, a.view(t), `Board review: "accepted" recorded in Proton; its reminders or single dates are not yet (Proton answered HTTP 503, code 0)`)
}

// The switch is turned off while only the reminders wait: Proton holds the
// answer, and the drop does not say otherwise.
func TestAnswersViewDroppedWhileOnlyRemindersWait(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
	wantAnswer(t, a.putDAV(t, a.reminders(t)), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
		t.Fatal(err)
	}
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	v := a.view(t)
	if len(v.Activity) == 0 || v.Activity[0].Text != `Board review: "accepted" recorded in Proton; anything still waiting was dropped: answering invitations was turned off; the reply had left` {
		t.Fatalf("activity = %v", texts(v))
	}
}

// A send that was called and never left is not sent because its draft is
// gone, or still read unsent once the grace had passed: the activity says
// that, not that pcb could not prepare it.
func TestAnswersViewNotSentAfterTheSendWasCalled(t *testing.T) {
	t.Parallel()
	t.Run("the draft is gone", func(t *testing.T) {
		t.Parallel()
		a := newAnswerRig(t, seedInvitation(nil))
		in := a.killedAt(t, false, isSend)
		c := api.New(a.f.Login(t, a.f.Username), api.Options{BaseURL: a.f.URL})
		if err := mail.DeleteDraft(t.Context(), c, in.DraftID); err != nil {
			t.Fatal(err)
		}
		a.restart(t)
		a.idle(t)
		wantTexts(t, a.view(t), `Board review: "accepted" not sent to `+answerBoss+` (the reply's draft is gone from Proton Mail)`)
	})
	t.Run("still unsent after the grace", func(t *testing.T) {
		t.Parallel()
		a := newAnswerRig(t, seedInvitation(nil))
		a.killedAt(t, false, isSend)
		a.restart(t)
		a.idle(t)
		a.after(t, 2*time.Minute)
		a.after(t, 10*time.Minute)
		if d := a.after(t, time.Hour); d != 0 {
			t.Fatalf("waits %v, want nothing left", d)
		}
		v := a.view(t)
		if len(v.Activity) == 0 || v.Activity[0].Text != `Board review: "accepted" not sent to `+answerBoss+` (the reply's draft still read unsent 15 minutes after the send)` {
			t.Fatalf("activity = %v", texts(v))
		}
	})
	t.Run("still unsent within the grace", func(t *testing.T) {
		t.Parallel()
		a := newAnswerRig(t, seedInvitation(nil))
		a.killedAt(t, false, isSend)
		a.restart(t)
		a.idle(t)
		a.after(t, 2*time.Minute)
		if p := a.pending(t); len(p) != 1 || p[0].Stage != service.StageOutcomeUnknown {
			t.Fatalf("pending = %+v, want one outcome-unknown", p)
		}
	})
}

// The causes an entry gives are about what failed, never a reason pcb does
// not have: a cause nothing names says only that pcb could not complete it.
func TestAnswersViewCausesAreTrue(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) {
			return unreadable(req), nil // the organizer's keys come back in a shape pcb cannot read
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusBadGateway, "reply-not-sent")
	v := a.view(t)
	wantTexts(t, v, `Board review: "accepted" not sent to `+answerBoss+` (pcb could not complete it: see its log)`)
}

// A connection that breaks is the network's failure, whatever error the
// transport gives (here a bare one, as an io.EOF is): Proton gave no usable
// answer.
func TestAnswersViewBrokenConnectionIsNoUsableAnswer(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) {
			return nil, errReset // the lookup of the organizer's keys never gets an answer
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusBadGateway, "reply-not-sent")
	wantTexts(t, a.view(t), `Board review: "accepted" not sent to `+answerBoss+` (Proton gave no usable answer)`)
}

// An answer going normally raises no alert while its first try runs: the
// send is held, Health lists nothing, and once it is done nothing is left.
// A try that returned with its outcome unknown is listed at once.
func TestHealthAnswersLeavesAFirstTryRunning(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	reached, release := make(chan struct{}), make(chan struct{})
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		close(reached)
		<-release
		return send()
	}, nil)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- a.putDAV(t, body) }()
	await(t, reached, "the send")
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v while the first try runs, want none", p)
	}
	if log := a.answerLog(t); len(log.Intents) != 1 || log.Intents[0].Step != store.StepSending {
		t.Fatalf("precondition: intents %+v, want one at sending", log.Intents)
	}
	close(release)
	if rec := <-done; rec.Code != http.StatusNoContent {
		t.Fatalf("PUT = %d", rec.Code)
	}
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v once recorded, want none", p)
	}
}

// What a killed process left is listed at once, with no try of its own.
func TestHealthAnswersListsWhatAKilledProcessLeft(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.killedAt(t, false, isSend)
	a.restart(t)
	a.idle(t)
	if h, err := a.svc.Health(t.Context()); err != nil || len(h.Answers) != 1 || h.Answers[0].Stage != service.StageOutcomeUnknown {
		t.Fatalf("Health after the kill = %+v, %v; want one outcome-unknown answer", h.Answers, err)
	}
}

// AnswersView says whether Proton lets pcb send email as the running Serve
// last read it (with the settings, every settingsRefresh), and nothing
// where no Serve runs.
func TestAnswersViewMailAvailableFromServe(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	if got := a.view(t).MailAvailable; got == nil || !*got {
		t.Fatalf("MailAvailable = %v while Serve read mail allowed, want true", got)
	}
	a.f.DenyMail(true)
	a.clk.advance(10*time.Minute + time.Second)
	a.s.next(t, false)
	if got := a.view(t).MailAvailable; got == nil || *got {
		t.Errorf("MailAvailable = %v after Serve read mail denied, want false", got)
	}
	a.s.cancel() // Serve ends, the service stays open
	err := <-a.s.done
	a.s.done <- err
	if got := a.view(t).MailAvailable; got != nil {
		t.Errorf("MailAvailable = %v with no Serve running, want nil", *got)
	}
}

// Proton acknowledged the status, the rows could not be read, and the switch
// was turned off: pcb never saw the answer held, and says it cannot check.
func TestAnswersViewDroppedAfterAnAcknowledgementOnly(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, a.cutReadBack())
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	v := a.view(t)
	if len(v.Activity) == 0 || v.Activity[0].Text != `Board review: "accepted" dropped, and pcb could not tell whether Proton kept it: answering invitations was turned off; the reply had left` {
		t.Fatalf("activity = %v", texts(v))
	}
}

// The row shows another answer than pcb's when the answer is dropped: the
// entry never says Proton holds pcb's. When pcb's status was only
// acknowledged, never read back, pcb cannot tell an answer given elsewhere
// from one Proton did not keep: the entry says so, and does not claim the
// invitation was answered elsewhere.
func TestAnswersViewDroppedWhenAnotherAnswerWasGiven(t *testing.T) {
	t.Parallel()
	t.Run("pcb's status was only acknowledged", func(t *testing.T) {
		t.Parallel()
		var id string
		a := newAnswerRig(t, seedInvitation(&id, wasAccepted))
		a.hook(nil, a.cutReadBack())
		wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "ACCEPTED", "DECLINED")), http.StatusNoContent, "")
		a.untilIdle(t, 30*time.Second)
		a.elsewhere(t, id, events.StatusAccepted)
		a.hook(nil, nil)
		a.after(t, 30*time.Second)
		v := a.view(t)
		if len(v.Activity) == 0 || v.Activity[0].Text != `Board review: "declined" dropped, and pcb could not tell whether Proton kept it: the invitation shows another answer; the reply had left` {
			t.Fatalf("activity = %v", texts(v))
		}
	})
	t.Run("pcb's status was seen, its reminders wait", func(t *testing.T) {
		t.Parallel()
		var id string
		a := newAnswerRig(t, seedInvitation(&id))
		a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
		wantAnswer(t, a.putDAV(t, a.reminders(t)), http.StatusNoContent, "")
		a.untilIdle(t, 30*time.Second)
		a.elsewhere(t, id, events.StatusDeclined)
		a.hook(nil, nil)
		a.after(t, 30*time.Second)
		v := a.view(t)
		if len(v.Activity) == 0 || v.Activity[0].Text != `Board review: "accepted" dropped: the invitation was answered elsewhere; the reply had left` {
			t.Fatalf("activity = %v", texts(v))
		}
	})
}

// An answer finished by the background after pcb stopped before its email:
// the email leaves, the status is acknowledged and the rows cannot be read,
// and the entry says pcb cannot check.
func TestAnswersViewResumedAnswerStatusNotKnown(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.killedAt(t, false, isUpload)
	a.reopen(t)
	a.hook(nil, a.cutReadBack())
	a.mu.Lock()
	a.writes = nil
	a.mu.Unlock()
	a.wire()
	a.run(t)
	a.idle(t)
	if n := len(a.f.SentMail()); n != 1 {
		t.Fatalf("%d emails, want the resumed one", n)
	}
	wantTexts(t, a.view(t),
		`Board review: "accepted" sent to `+answerBoss+`; pcb could not check that Proton holds it (Proton could not be read back to check it)`,
		`Board review: "accepted" sent to `+answerBoss)
}

// A cause pcb has no words for is said to be so, and its own text goes to
// the log (an error of pcb's own, never Proton's text, the address or the
// title).
func TestAnswersViewUnnamedCauseIsLogged(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) {
			return unreadable(req), nil
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusBadGateway, "reply-not-sent")
	s := a.logs.String()
	if !strings.Contains(s, `error="`) && !strings.Contains(s, "error=") || strings.Contains(s, answerBoss) || strings.Contains(s, "Board review") {
		t.Errorf("the log lacks the underlying error, or names the event:\n%s", s)
	}
	if !strings.Contains(s, "looking up") {
		t.Errorf("the log lacks the underlying error:\n%s", s)
	}
}

// What answerCause says for each kind of cause, and that the cause of a
// failure wins over the failure of a clean-up that joins it.
func TestAnswerCause(t *testing.T) {
	t.Parallel()
	httpErr := func(status int) error { return &api.Error{Status: status, Code: 7} }
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no session or keys", fmt.Errorf("%w: %w", service.ErrNotTried, errors.New("the login ended")), "pcb had no usable Proton session or keys"},
		{"draft unread", fmt.Errorf("%w: %w", mail.ErrDraftUnread, errors.New("x")), "the reply's draft could not be read"},
		{"request not made", fmt.Errorf("encrypting the body: %w", api.ErrNotSent), "the request could not be made"},
		{"draft gone beats the send's failure", errors.Join(httpErr(502), mail.ErrDraftGone), "the reply's draft is gone from Proton Mail"},
		{"Proton's refusal", httpErr(422), "Proton answered HTTP 422, code 7"},
		{"nothing names it", errors.New("a key does not parse"), "pcb could not complete it: see its log"},
	} {
		if got := service.AnswerCause(tc.err); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The row is gone, or the organizer changed the event, after pcb saw its
// status held: the drop does not claim Proton holds the answer.
func TestAnswersViewDroppedWhenTheRowIsGoneOrChanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(a *answerRig, id string)
		want   string
	}{
		{"gone", func(a *answerRig, id string) { a.f.DeleteEvent(a.cal, id) },
			`Board review: "accepted" dropped, and pcb could not tell whether Proton kept it: the invitation is gone; the reply had left`},
		{"changed", func(a *answerRig, id string) {
			e := invitation()
			e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1)
			a.f.UpdateEvent(a.cal, id, e)
		}, `Board review: "accepted" dropped, and pcb could not tell whether Proton kept it: the organizer changed the event; the reply had left`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
			wantAnswer(t, a.putDAV(t, a.reminders(t)), http.StatusNoContent, "")
			a.untilIdle(t, 30*time.Second)
			tc.change(a, id)
			a.hook(nil, nil)
			a.after(t, 30*time.Second)
			if v := a.view(t); len(v.Activity) == 0 || v.Activity[0].Text != tc.want {
				t.Fatalf("activity = %v", texts(v))
			}
		})
	}
}

// The email never left and the status was never written when the organizer
// changes the event: the entry does not suggest pcb wrote anything.
func TestAnswersViewDroppedNeverWrittenWhenChanged(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.killedAt(t, false, isUpload)
	e := invitation()
	e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1)
	a.f.UpdateEvent(a.cal, id, e)
	a.restart(t)
	a.idle(t)
	v := a.view(t)
	if len(v.Activity) == 0 || v.Activity[0].Text != `Board review: "accepted" dropped: the organizer changed the event; no reply was sent` {
		t.Fatalf("activity = %v", texts(v))
	}
}

// Acknowledged but unread, then seen on the next try (reminders still
// failing), then the switch is turned off: Proton is known to hold the status.
func TestAnswersViewUnseenThenSeenThenOff(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	cut := a.cutReadBack()
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isPersonal(req) {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		}
		return cut(req)
	})
	wantAnswer(t, a.putDAV(t, a.reminders(t)), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	a.hook(nil, failing(http.StatusServiceUnavailable, isPersonal))
	a.after(t, 30*time.Second)
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
		t.Fatal(err)
	}
	a.after(t, 30*time.Second)
	v := a.view(t)
	if len(v.Activity) == 0 || !strings.HasPrefix(v.Activity[0].Text, `Board review: "accepted" recorded in Proton; anything still waiting was dropped: `) {
		t.Fatalf("activity = %v", texts(v))
	}
}
