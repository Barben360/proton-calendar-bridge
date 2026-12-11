package service_test

// What an account's answers look like from outside: Health.Answers (which
// the alerts come from), the activity in words (AnswersView) and what a
// stranger's title may do to either.

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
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
		`Board review: "accepted" sent to `+answerBoss+`; Proton has not recorded it yet (Proton answered HTTP 503, code 0)`,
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
		`Board review: "accepted" sent to `+answerBoss+`; Proton has not recorded it yet (Proton answered HTTP 503, code 0)`,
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
	wantTexts(t, a.view(t), `Board review: "accepted" may have been sent to `+answerBoss+` (Proton gave no usable answer)`)
	hold.Release()
	await(t, hold.Done(), "the late send")
	a.after(t, 30*time.Second)
	if p := a.pending(t); len(p) != 0 {
		t.Errorf("pending = %+v once resolved, want none", p)
	}
}

// An answer that sends no email never says one was sent, nor does its alert
// data: only that Proton does not hold the answer yet.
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
	wantTexts(t, a.view(t), `Board review: Proton has not recorded "accepted" yet (Proton answered HTTP 503, code 0)`)
	a.hook(nil, nil)
	a.after(t, 30*time.Second)
	wantTexts(t, a.view(t),
		`Board review: "accepted" recorded in Proton`,
		`Board review: Proton has not recorded "accepted" yet (Proton answered HTTP 503, code 0)`)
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

// What an entry says is true of every kind, written before it held the
// answer or after, with or without an email; a stranger's words are shown
// on one line, with nothing that changes the direction of the text.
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
		{"not sent, draft left", at(store.ActivityReplyNotSent, detail("pcb could not prepare it; its draft is still in Proton Mail")),
			`Kickoff: "accepted" not sent to bob@partner.org (pcb could not prepare it; its draft is still in Proton Mail)`},
		{"not sent, older", at(store.ActivityReplyNotSent, both(older, detail("pcb could not prepare it"))), `Kickoff: reply not sent to bob@partner.org (pcb could not prepare it)`},
		{"not recorded, no email to send", at(store.ActivityReplyNotSent, both(noMail, detail("pcb could not prepare it"))), `Kickoff: "accepted" was not recorded (pcb could not prepare it)`},
		{"outcome unknown", at(store.ActivityReplyOutcomeUnknown, detail("Proton gave no usable answer")), `Kickoff: "accepted" may have been sent to bob@partner.org (Proton gave no usable answer)`},
		{"pending, emailed", at(store.ActivityStatusPending, detail("Proton answered HTTP 503, code 0")),
			`Kickoff: "accepted" sent to bob@partner.org; Proton has not recorded it yet (Proton answered HTTP 503, code 0)`},
		{"pending, no email", at(store.ActivityStatusPending, both(noMail, detail("Proton gave no usable answer"))), `Kickoff: Proton has not recorded "accepted" yet (Proton gave no usable answer)`},
		{"pending, older (cannot tell of an email)", at(store.ActivityStatusPending, both(older, detail("Proton gave no usable answer"))), `Kickoff: Proton has not recorded the answer yet (Proton gave no usable answer)`},
		{"recorded", at(store.ActivityStatusRecorded, nil), `Kickoff: "accepted" recorded in Proton`},
		{"recorded, reminders refused", at(store.ActivityStatusRecorded, detail("Proton refused the reminders: Proton answered HTTP 422, code 2001")),
			`Kickoff: "accepted" recorded in Proton; Proton refused the reminders: Proton answered HTTP 422, code 2001`},
		{"recorded, older", at(store.ActivityStatusRecorded, older), `Kickoff: the answer recorded in Proton`},
		{"dropped", at(store.ActivityAnswerDropped, detail("the event has ended; the reply had left")), `Kickoff: "accepted" dropped: the event has ended; the reply had left`},
		{"dropped, no email", at(store.ActivityAnswerDropped, both(noMail, detail("answering invitations was turned off; no reply was sent"))),
			`Kickoff: "accepted" dropped: answering invitations was turned off; no reply was sent`},
		{"dropped, older", at(store.ActivityAnswerDropped, both(older, detail("the invitation is gone; no reply was sent"))), `Kickoff: the answer dropped: the invitation is gone; no reply was sent`},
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
		`Old one: Proton has not recorded the answer yet (Proton gave no usable answer)`,
		`Old one: reply sent to `+answerBoss)
}
