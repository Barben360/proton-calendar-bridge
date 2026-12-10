package mail_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

// orderLog is an ordered log shared by a journal and the tap.
type orderLog struct {
	mu   sync.Mutex
	list []string
}

func (e *orderLog) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *orderLog) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.list)
}

// journal is an in-memory mail.Journal: what was recorded, failures on
// demand, and a hook told the draft's ID once recorded.
type journal struct {
	mu                       sync.Mutex
	log                      *orderLog
	drafted                  []string
	sending                  int
	failDrafted, failSending bool
	onDrafted                func(id string)
}

var errJournal = errors.New("journal: disk full")

func (j *journal) Drafted(_ context.Context, id string) error {
	if j.log != nil {
		j.log.add("Drafted")
	}
	if j.failDrafted {
		return errJournal
	}
	j.mu.Lock()
	j.drafted = append(j.drafted, id)
	j.mu.Unlock()
	if j.onDrafted != nil {
		j.onDrafted(id)
	}
	return nil
}

func (j *journal) Sending(context.Context) error {
	if j.log != nil {
		j.log.add("Sending")
	}
	if j.failSending {
		return errJournal
	}
	j.mu.Lock()
	j.sending++
	j.mu.Unlock()
	return nil
}

func (j *journal) recorded() ([]string, int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.drafted), j.sending
}

func clock() time.Time { return now }

// send is mail.Send of m to to from the rig's member, at clock.
func (r *rig) send(t *testing.T, ctx context.Context, to string, m mail.Message, draftID string, j mail.Journal) mail.Result {
	t.Helper()
	rcp := r.lookup(t, to)
	return mail.Send(ctx, r.c, r.from, r.kr, to, rcp, m, draftID, j, clock)
}

// state is the draft's state, read with a fresh request.
func (r *rig) state(t *testing.T, id string) mail.State {
	t.Helper()
	st, err := mail.DraftState(t.Context(), r.c, id)
	if err != nil {
		t.Fatalf("DraftState: %v", err)
	}
	return st
}

func msgPath(id string) string { return "/mail/v4/messages/" + id }

func wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Minute):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestSendDeliversOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, r.internal)
	j := &journal{}
	res := r.send(t, t.Context(), r.internal, m, "", j)
	if res.Outcome != mail.OutcomeSent || res.Cause != nil || res.DraftID == "" {
		t.Fatalf("Send = %+v, want sent", res)
	}
	sent := r.f.SentMail()
	if len(sent) != 1 || sent[0].DraftID != res.DraftID || sent[0].ICS != string(m.ICS) {
		t.Fatalf("sent = %+v, want the reply from draft %s", sent, res.DraftID)
	}
	if drafted, sending := j.recorded(); !slices.Equal(drafted, []string{res.DraftID}) || sending != 1 {
		t.Errorf("journal = drafted %v, sending %d; want [%s], 1", drafted, sending, res.DraftID)
	}
	if st := r.state(t, res.DraftID); st != mail.StateSent {
		t.Errorf("draft %v, want sent", st)
	}
}

// A 502 may have sent the email: it is sent once, never again, and the
// draft, still unsent within the grace, is kept with the outcome unknown.
func TestSendOnceOn5xx(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	j := &journal{onDrafted: func(id string) { r.f.FailNext(http.MethodPost, msgPath(id), 502, 0, 0) }}
	res := r.send(t, t.Context(), clearAddr, m, "", j)
	if res.Outcome != mail.OutcomeUnknown || res.DraftID == "" || !errors.Is(res.Cause, mail.ErrAmbiguous) {
		t.Fatalf("Send = %+v, want unknown (ambiguous)", res)
	}
	if n := len(r.tap.sent(http.MethodPost, msgPath(res.DraftID))); n != 1 {
		t.Errorf("%d send requests, want exactly 1", n)
	}
	if n := len(r.tap.sent(http.MethodGet, msgPath(res.DraftID))); n != 1 {
		t.Errorf("%d reads of the draft, want 1 (resolved at once)", n)
	}
	if len(r.f.SentMail()) != 0 {
		t.Errorf("sent = %+v, want none", r.f.SentMail())
	}
	if n := len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")); n != 0 {
		t.Errorf("%d deletes within the grace, want 0", n)
	}
	if st := r.state(t, res.DraftID); st != mail.StateDraft {
		t.Errorf("draft %v, want kept", st)
	}
}

// A definite refusal (a 4xx about the request, or nothing sent) deletes the
// draft: not sent. A 429 is about the session, not the request: read back.
func TestSend4xxNotSentDeletesDraft(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	t.Run("422", func(t *testing.T) {
		j := &journal{onDrafted: func(id string) { r.f.FailNext(http.MethodPost, msgPath(id), 422, 2001, 0) }}
		before := len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete"))
		res := r.send(t, t.Context(), clearAddr, m, "", j)
		if res.Outcome != mail.OutcomeNotSent || res.DraftID == "" || res.Cause == nil {
			t.Fatalf("Send = %+v, want not sent", res)
		}
		if n := len(r.tap.sent(http.MethodPost, msgPath(res.DraftID))); n != 1 {
			t.Errorf("%d send requests, want 1", n)
		}
		if n := len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")) - before; n != 1 {
			t.Errorf("%d deletes, want 1", n)
		}
		if st := r.state(t, res.DraftID); st != mail.StateGone {
			t.Errorf("draft %v, want deleted", st)
		}
	})
	t.Run("not sent", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		j := &journal{}
		var id string
		j.onDrafted = func(d string) { id = d }
		res := mail.Send(ctx, r.c, r.from, r.kr, clearAddr, r.lookup(t, clearAddr), m, "", sendingHook{j, cancel}, clock)
		if res.Outcome != mail.OutcomeNotSent || res.DraftID != id {
			t.Fatalf("Send (context gone before the send) = %+v, want not sent", res)
		}
		if n := len(r.tap.sent(http.MethodPost, msgPath(id))); n != 0 {
			t.Errorf("%d send requests, want 0", n)
		}
		if n := len(r.tap.sent(http.MethodGet, msgPath(id))); n != 0 {
			t.Errorf("%d reads of the draft, want 0 (a definite failure is not resolved)", n)
		}
	})
	t.Run("429", func(t *testing.T) {
		j := &journal{onDrafted: func(id string) { r.f.FailNext(http.MethodPost, msgPath(id), 429, 0, 30) }}
		res := r.send(t, t.Context(), clearAddr, m, "", j)
		if res.Outcome != mail.OutcomeUnknown {
			t.Fatalf("Send = %+v, want unknown (read back, not deleted)", res)
		}
		if st := r.state(t, res.DraftID); st != mail.StateDraft {
			t.Errorf("draft %v, want kept", st)
		}
	})
	if len(r.f.SentMail()) != 0 {
		t.Errorf("sent = %+v, want none", r.f.SentMail())
	}
}

// sendingHook is j with cancel called once Sending is recorded: the
// caller's context ends right before the send.
type sendingHook struct {
	*journal
	cancel context.CancelFunc
}

func (s sendingHook) Sending(ctx context.Context) error {
	err := s.journal.Sending(ctx)
	s.cancel()
	return err
}

// The caller gives up on a send that Proton completes afterwards: unknown
// at once, the draft kept; read back later, sent, with one email.
func TestSendTimeoutResolvedSent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held := make(chan *protontest.Hold, 1)
	j := &journal{onDrafted: func(id string) {
		h := r.f.HoldNextLost(http.MethodPost, msgPath(id))
		held <- h
		go func() { <-h.Reached(); cancel() }() // the caller's deadline, once the send is in flight
	}}
	res := r.send(t, ctx, clearAddr, m, "", j)
	if res.Outcome != mail.OutcomeUnknown || res.DraftID == "" {
		t.Fatalf("Send = %+v, want unknown", res)
	}
	if st := r.state(t, res.DraftID); st != mail.StateDraft {
		t.Fatalf("draft %v, want kept", st)
	}
	if len(r.f.SentMail()) != 0 {
		t.Fatalf("sent = %+v before Proton completes, want none", r.f.SentMail())
	}
	h := <-held
	h.Release()
	wait(t, h.Done(), "the held send")
	got := mail.Resolve(t.Context(), r.c, res.DraftID, now, now.Add(time.Minute))
	if got.Outcome != mail.OutcomeSent || got.DraftID != res.DraftID || got.Cause != nil {
		t.Fatalf("Resolve = %+v, want sent", got)
	}
	if sent := r.f.SentMail(); len(sent) != 1 || sent[0].DraftID != res.DraftID {
		t.Errorf("sent = %+v, want exactly one email", sent)
	}
	if n := len(r.tap.sent(http.MethodPost, msgPath(res.DraftID))); n != 1 {
		t.Errorf("%d send requests, want 1", n)
	}
}

// The send times out and the read-back fails: unknown, the draft kept, the
// journal at Sending.
func TestSendTimeoutResolveFails(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	j := &journal{onDrafted: func(id string) {
		h := r.f.HoldNext(http.MethodPost, msgPath(id))
		t.Cleanup(h.Release)
		r.tap.cutWhen(http.MethodPost, msgPath(id), h.Reached())
		for range 3 { // a GET is tried three times on a 5xx
			r.f.FailNext(http.MethodGet, msgPath(id), 503, 0, 0)
		}
	}}
	res := r.send(t, t.Context(), clearAddr, m, "", j)
	if res.Outcome != mail.OutcomeUnknown || res.DraftID == "" {
		t.Fatalf("Send = %+v, want unknown", res)
	}
	if n := len(r.tap.sent(http.MethodGet, msgPath(res.DraftID))); n != 3 {
		t.Errorf("%d reads of the draft, want 3 (resolved at once, each answered 503)", n)
	}
	if drafted, sending := j.recorded(); len(drafted) != 1 || sending != 1 {
		t.Errorf("journal = drafted %v, sending %d; want the draft and Sending", drafted, sending)
	}
	if st := r.state(t, res.DraftID); st != mail.StateDraft {
		t.Errorf("draft %v, want kept", st)
	}
	if n := len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")); n != 0 || len(r.f.SentMail()) != 0 {
		t.Errorf("%d deletes, %d emails; want none", n, len(r.f.SentMail()))
	}
}

func TestResolveGraceWindow(t *testing.T) {
	t.Parallel()
	if mail.SendGrace != 15*time.Minute {
		t.Fatalf("SendGrace = %v, want 15m", mail.SendGrace)
	}
	r := newRig(t)
	d := r.draft(t, clearAddr, r.reply(t, clearAddr))
	sendAt := now
	deletes := func() int { return len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")) }
	for _, at := range []time.Duration{14 * time.Minute, mail.SendGrace - time.Nanosecond} {
		res := mail.Resolve(t.Context(), r.c, d.ID, sendAt, sendAt.Add(at))
		if res.Outcome != mail.OutcomeUnknown || res.DraftID != d.ID || !errors.Is(res.Cause, mail.ErrAmbiguous) {
			t.Errorf("at +%v: %+v, want unknown", at, res)
		}
	}
	if n := deletes(); n != 0 || r.state(t, d.ID) != mail.StateDraft {
		t.Fatalf("%d deletes within the grace, want the draft kept", n)
	}
	res := mail.Resolve(t.Context(), r.c, d.ID, sendAt, sendAt.Add(15*time.Minute))
	if res.Outcome != mail.OutcomeNotSent || res.DraftID != d.ID {
		t.Fatalf("at +15m: %+v, want not sent", res)
	}
	if n := deletes(); n != 1 || r.state(t, d.ID) != mail.StateGone {
		t.Fatalf("%d deletes at +15m, want the draft deleted", n)
	}
	if res := mail.Resolve(t.Context(), r.c, d.ID, sendAt, sendAt.Add(time.Hour)); res.Outcome != mail.OutcomeNotSent || deletes() != 1 {
		t.Errorf("gone: %+v with %d deletes, want not sent and no other delete", res, deletes())
	}
}

func TestResolveDeleteFailsUnknown(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	d := r.draft(t, clearAddr, r.reply(t, clearAddr))
	r.f.FailNext(http.MethodPut, "/mail/v4/messages/delete", 503, 0, 0)
	res := mail.Resolve(t.Context(), r.c, d.ID, now, now.Add(mail.SendGrace))
	if res.Outcome != mail.OutcomeUnknown || res.Cause == nil {
		t.Fatalf("Resolve = %+v, want unknown", res)
	}
	if n := len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")); n != 1 || r.state(t, d.ID) != mail.StateDraft {
		t.Errorf("%d delete calls, want 1, and the draft still there", n)
	}
}

func TestJournalOrder(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	rcp := r.lookup(t, clearAddr)
	log := &orderLog{}
	r.tap.logTo(log.add)
	res := mail.Send(t.Context(), r.c, r.from, r.kr, clearAddr, rcp, m, "", &journal{log: log}, clock)
	if res.Outcome != mail.OutcomeSent {
		t.Fatalf("Send = %+v, want sent", res)
	}
	want := []string{"POST /mail/v4/messages", "Drafted", "POST /mail/v4/attachments", "Sending", "POST " + msgPath(res.DraftID)}
	if got := log.all(); !slices.Equal(got, want) {
		t.Errorf("order:\n%q\nwant\n%q", got, want)
	}
}

// A journal that cannot record the draft, or the send, stops before the
// send: the draft is deleted, not sent.
func TestJournalFailureDeletesDraft(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	for name, j := range map[string]*journal{"Drafted": {failDrafted: true}, "Sending": {failSending: true}} {
		t.Run(name, func(t *testing.T) {
			res := r.send(t, t.Context(), clearAddr, m, "", j)
			if res.Outcome != mail.OutcomeNotSent || res.DraftID == "" || !errors.Is(res.Cause, errJournal) {
				t.Fatalf("Send = %+v, want not sent for the journal", res)
			}
			if n := len(r.tap.sent(http.MethodPost, msgPath(res.DraftID))); n != 0 {
				t.Errorf("%d send requests, want 0", n)
			}
			if st := r.state(t, res.DraftID); st != mail.StateGone {
				t.Errorf("draft %v, want deleted", st)
			}
		})
	}
	if n := len(r.tap.sent(http.MethodPost, "/mail/v4/attachments")); n != 1 {
		t.Errorf("%d uploads, want 1 (none after a failed Drafted)", n)
	}
	if len(r.f.SentMail()) != 0 {
		t.Errorf("sent = %+v, want none", r.f.SentMail())
	}
}

func TestSendExistingDraftAlreadySent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d := r.draft(t, clearAddr, m)
	if err := mail.SendDraft(t.Context(), r.c, d, r.kr, clearAddr, r.lookup(t, clearAddr), m); err != nil {
		t.Fatal(err)
	}
	j := &journal{}
	res := r.send(t, t.Context(), clearAddr, m, d.ID, j)
	if res.Outcome != mail.OutcomeSent || res.DraftID != d.ID {
		t.Fatalf("Send = %+v, want sent", res)
	}
	if n := len(r.tap.sent(http.MethodPost, msgPath(d.ID))); n != 1 || len(r.f.SentMail()) != 1 {
		t.Errorf("%d send requests, %d emails; want the first only", n, len(r.f.SentMail()))
	}
	if drafted, sending := j.recorded(); len(drafted) != 0 || sending != 0 {
		t.Errorf("journal = drafted %v, sending %d; want untouched", drafted, sending)
	}
}

func TestSendExistingDraftGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d := r.draft(t, clearAddr, m)
	if err := mail.DeleteDraft(t.Context(), r.c, d.ID); err != nil {
		t.Fatal(err)
	}
	j := &journal{}
	res := r.send(t, t.Context(), clearAddr, m, d.ID, j)
	if res.Outcome != mail.OutcomeNotSent || res.DraftID != d.ID {
		t.Fatalf("Send = %+v, want not sent", res)
	}
	if n := len(r.tap.sent(http.MethodPost, msgPath(d.ID))); n != 0 || len(r.f.SentMail()) != 0 {
		t.Errorf("%d send requests, %d emails; want none", n, len(r.f.SentMail()))
	}
	if _, sending := j.recorded(); sending != 0 {
		t.Error("Sending recorded for a gone draft")
	}
}

// After a restart a draft without its ICS gets it, once; one with it is
// sent as it is. Neither is journalled as drafted again.
func TestSendExistingDraftAttachesICS(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	bare, err := mail.CreateDraft(t.Context(), r.c, r.from, r.kr, clearAddr, m)
	if err != nil {
		t.Fatal(err)
	}
	full := r.draft(t, clearAddr, m)
	uploads := func() int { return len(r.tap.sent(http.MethodPost, "/mail/v4/attachments")) }
	for i, tc := range []struct {
		id      string
		uploads int
	}{{bare.ID, 1}, {full.ID, 0}} {
		before := uploads()
		j := &journal{}
		res := r.send(t, t.Context(), clearAddr, m, tc.id, j)
		if res.Outcome != mail.OutcomeSent || res.DraftID != tc.id {
			t.Fatalf("draft %d: Send = %+v, want sent", i, res)
		}
		if n := uploads() - before; n != tc.uploads {
			t.Errorf("draft %d: %d uploads, want %d", i, n, tc.uploads)
		}
		if drafted, sending := j.recorded(); len(drafted) != 0 || sending != 1 {
			t.Errorf("draft %d: journal = drafted %v, sending %d; want Sending only", i, drafted, sending)
		}
		if sent := r.f.SentMail(); len(sent) != i+1 || sent[i].DraftID != tc.id || sent[i].ICS != string(m.ICS) {
			t.Errorf("draft %d: sent = %+v, want the reply with its ICS", i, sent)
		}
	}
}
