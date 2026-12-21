package mail_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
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
	return mail.Send(ctx, r.c, r.from, r.kr, one(to, rcp), m, draftID, j, clock)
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

// A send that cannot have left (api.MayHaveApplied false: a 3xx or 4xx,
// 429 and 401 included, or nothing sent) deletes the draft: not sent. The
// delete runs even when the caller gave up.
func TestSend4xxNotSentDeletesDraft(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	deletes := func() int { return len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")) }
	failSend := func(status, code int) func(context.CancelFunc, string) {
		return func(_ context.CancelFunc, id string) { r.f.FailNext(http.MethodPost, msgPath(id), status, code, 0) }
	}
	for _, tc := range []struct {
		name             string
		drafted, sending func(cancel context.CancelFunc, id string)
		sends, uploads   int
	}{
		{name: "422", drafted: failSend(422, 2001), sends: 1, uploads: 1},
		{name: "429", drafted: failSend(429, 0), sends: 1, uploads: 1},
		{name: "401", drafted: failSend(401, 401), sends: 1, uploads: 1}, // no refresh: the session ended
		{name: "cancelled before the send", sending: func(cancel context.CancelFunc, _ string) { cancel() }, uploads: 1},
		{name: "cancelled at Drafted", drafted: func(cancel context.CancelFunc, _ string) { cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var id string
			j := &journal{onDrafted: func(d string) {
				id = d
				if tc.drafted != nil {
					tc.drafted(cancel, d)
				}
			}}
			var jj mail.Journal = j
			if tc.sending != nil {
				jj = sendingHook{j, func() { tc.sending(cancel, id) }}
			}
			rcp := r.lookup(t, clearAddr)
			d0, u0 := deletes(), len(r.tap.sent(http.MethodPost, "/mail/v4/attachments"))
			res := mail.Send(ctx, r.c, r.from, r.kr, one(clearAddr, rcp), m, "", jj, clock)
			if res.Outcome != mail.OutcomeNotSent || res.DraftID == "" || res.DraftID != id || res.Cause == nil || res.DraftLeft {
				t.Fatalf("Send = %+v, want not sent, the draft deleted", res)
			}
			if n := len(r.tap.sent(http.MethodPost, msgPath(id))); n != tc.sends {
				t.Errorf("%d send requests, want %d", n, tc.sends)
			}
			if n := len(r.tap.sent(http.MethodPost, "/mail/v4/attachments")) - u0; n != tc.uploads {
				t.Errorf("%d uploads, want %d", n, tc.uploads)
			}
			if n := len(r.tap.sent(http.MethodGet, msgPath(id))); n != 0 {
				t.Errorf("%d reads of the draft, want 0 (a definite failure is not resolved)", n)
			}
			if n := deletes() - d0; n != 1 {
				t.Errorf("%d deletes, want 1", n)
			}
			if st := r.state(t, id); st != mail.StateGone {
				t.Errorf("draft %v, want deleted", st)
			}
		})
	}
	if len(r.f.SentMail()) != 0 {
		t.Errorf("sent = %+v, want none", r.f.SentMail())
	}
}

// A draft whose delete fails after a refused send is reported left behind.
func TestSendRefusedDraftLeft(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	j := &journal{onDrafted: func(id string) {
		r.f.FailNext(http.MethodPost, msgPath(id), 422, 2001, 0)
		r.f.FailNext(http.MethodPut, "/mail/v4/messages/delete", 503, 0, 0)
	}}
	res := r.send(t, t.Context(), clearAddr, m, "", j)
	if res.Outcome != mail.OutcomeNotSent || !res.DraftLeft || res.DraftID == "" {
		t.Fatalf("Send = %+v, want not sent with the draft left", res)
	}
	if st := r.state(t, res.DraftID); st != mail.StateDraft {
		t.Errorf("draft %v, want still there", st)
	}
}

// A send that times out after Proton applied it reads back sent at once:
// sent, one send request.
func TestSendAmbiguousResolvedSentAtOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	var path string
	var applied <-chan struct{}
	j := &journal{onDrafted: func(id string) {
		path = msgPath(id)
		h := r.f.HoldNextLost(http.MethodPost, path)
		r.tap.cutWhen(http.MethodPost, path, h.Reached()) // the answer never arrives
		go func() { <-h.Reached(); h.Release() }()        // Proton applies it once the client gave up
		applied = h.Done()
	}}
	r.tap.logTo(func(req string) { // the read-back waits until Proton has applied the send
		if path != "" && req == http.MethodGet+" "+path {
			wait(t, applied, "Proton applying the send")
		}
	})
	res := r.send(t, t.Context(), clearAddr, m, "", j)
	if res.Outcome != mail.OutcomeSent || res.Cause != nil || res.DraftLeft {
		t.Fatalf("Send = %+v, want sent", res)
	}
	if n := len(r.tap.sent(http.MethodPost, path)); n != 1 {
		t.Errorf("%d send requests, want 1", n)
	}
	if n := len(r.tap.sent(http.MethodGet, path)); n != 1 {
		t.Errorf("%d reads of the draft, want 1", n)
	}
	if sent := r.f.SentMail(); len(sent) != 1 {
		t.Errorf("sent = %+v, want one email", sent)
	}
}

// The grace runs from just before the send: a clock that jumps by
// SendGrace once the send request has gone out makes the immediate
// read-back past the grace (deleted, not sent) only if sendAt was taken
// before it.
func TestSendAtTakenBeforeTheSend(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	var path string
	j := &journal{onDrafted: func(id string) {
		path = msgPath(id)
		r.f.FailNext(http.MethodPost, path, 502, 0, 0)
	}}
	clk := func() time.Time {
		if path != "" && len(r.tap.sent(http.MethodPost, path)) > 0 {
			return now.Add(mail.SendGrace)
		}
		return now
	}
	res := mail.Send(t.Context(), r.c, r.from, r.kr, r.to(t, clearAddr), m, "", j, clk)
	if res.Outcome != mail.OutcomeNotSent || res.DraftLeft {
		t.Fatalf("Send = %+v, want not sent (the grace counted from before the send)", res)
	}
	if st := r.state(t, res.DraftID); st != mail.StateGone {
		t.Errorf("draft %v, want deleted", st)
	}
}

// sendingHook is j with after called once Sending is recorded.
type sendingHook struct {
	*journal
	after func()
}

func (s sendingHook) Sending(ctx context.Context) error {
	err := s.journal.Sending(ctx)
	s.after()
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
	res := mail.Send(t.Context(), r.c, r.from, r.kr, one(clearAddr, rcp), m, "", &journal{log: log}, clock)
	if res.Outcome != mail.OutcomeSent {
		t.Fatalf("Send = %+v, want sent", res)
	}
	want := []string{"POST /mail/v4/messages", "Drafted", "POST /mail/v4/attachments", "Sending", "POST " + msgPath(res.DraftID)}
	if got := log.all(); !slices.Equal(got, want) {
		t.Errorf("order:\n%q\nwant\n%q", got, want)
	}
}

// A reply that was not sent for a reason of pcb's own, whose draft Proton then
// refuses to delete, says the first as its cause: the failed delete is not
// the reason the reply was not sent (it is DeleteErr).
func TestNotSentCauseIsNotTheFailedDelete(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	r.f.FailNext(http.MethodPut, "/mail/v4/messages/delete", 503, 0, 0)
	res := r.send(t, t.Context(), clearAddr, m, "", &journal{failSending: true})
	var ae *api.Error
	if res.Outcome != mail.OutcomeNotSent || !res.DraftLeft || !errors.Is(res.Cause, errJournal) || errors.As(res.Cause, &ae) {
		t.Fatalf("Send = %+v, want not sent for the journal alone, the draft left", res)
	}
	if !errors.As(res.DeleteErr, &ae) || ae.Status != 503 {
		t.Errorf("DeleteErr = %v, want the failed delete", res.DeleteErr)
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
	if err := mail.SendDraft(t.Context(), r.c, d, r.kr, r.to(t, clearAddr), m); err != nil {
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

// After a restart a message that reads sent is Sent before anything else
// is looked at: an ICS key that does not open (here, no keyring) never
// makes Send abandon, and delete, a message that left.
func TestSendExistingSentMessageWithAnUnopenableKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d := r.draft(t, clearAddr, m)
	if err := mail.AttachICS(t.Context(), r.c, r.kr, &d, m); err != nil {
		t.Fatal(err)
	}
	if err := mail.SendDraft(t.Context(), r.c, d, r.kr, r.to(t, clearAddr), m); err != nil {
		t.Fatal(err)
	}
	if _, st, err := mail.LoadDraft(t.Context(), r.c, nil, d.ID); err != nil || st != mail.StateSent {
		t.Errorf("LoadDraft of a sent message without a keyring: %v, %v; want sent", st, err)
	}
	j := &journal{}
	res := mail.Send(t.Context(), r.c, r.from, nil, r.to(t, clearAddr), m, d.ID, j, clock)
	if res.Outcome != mail.OutcomeSent || res.DraftID != d.ID {
		t.Fatalf("Send = %+v, want sent", res)
	}
	if n := len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")); n != 0 || r.state(t, d.ID) != mail.StateSent {
		t.Errorf("%d delete requests, the message reads %v; want none, still sent", n, r.state(t, d.ID))
	}
	if _, sending := j.recorded(); sending != 0 || len(r.f.SentMail()) != 1 {
		t.Errorf("sending journalled %d times, %d emails; want 0 and the one", sending, len(r.f.SentMail()))
	}
}

// After a restart a draft that cannot be read is left as it is, and nothing
// is sent: a later Send may read it.
func TestSendExistingDraftUnread(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d := r.draft(t, clearAddr, m)
	r.f.FailNext(http.MethodGet, msgPath(d.ID), http.StatusForbidden, 9101, 0)
	j := &journal{}
	res := r.send(t, t.Context(), clearAddr, m, d.ID, j)
	if res.Outcome != mail.OutcomeNotSent || !errors.Is(res.Cause, mail.ErrDraftUnread) || !res.DraftLeft || res.DraftID != d.ID {
		t.Fatalf("Send = %+v, want not sent, the draft unread and left", res)
	}
	if _, sending := j.recorded(); sending != 0 || len(r.f.SentMail()) != 0 || r.state(t, d.ID) != mail.StateDraft {
		t.Errorf("sending journalled %d times, %d emails, the draft reads %v; want nothing done", sending, len(r.f.SentMail()), r.state(t, d.ID))
	}
	if res := r.send(t, t.Context(), clearAddr, m, d.ID, j); res.Outcome != mail.OutcomeSent || len(r.f.SentMail()) != 1 {
		t.Errorf("Send once it reads = %+v, want sent", res)
	}
}

// After a restart a draft without its ICS gets it, once; one with it is
// sent as it is. Neither is journalled as drafted again.
func TestSendExistingDraftAttachesICS(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	bare, err := mail.CreateDraft(t.Context(), r.c, r.from, r.kr, plain(clearAddr), m)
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

// One email to an internal, a clear and a PGP/MIME guest: one SentMail, To
// holds the three, and each opens the same body and ICS.
func TestSendToSeveralRecipientsOfEachScheme(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, r.internal)
	to := slices.Concat(r.to(t, r.internal), r.to(t, clearAddr), r.to(t, pgpAddr))
	res := mail.Send(t.Context(), r.c, r.from, r.kr, to, m, "", &journal{}, clock)
	if res.Outcome != mail.OutcomeSent {
		t.Fatalf("Send = %+v, want sent", res)
	}
	sent := r.f.SentMail()
	if len(sent) != 1 {
		t.Fatalf("%d emails, want 1", len(sent))
	}
	want := []string{r.internal, clearAddr, pgpAddr}
	if !slices.Equal(sent[0].To, want) {
		t.Errorf("To = %v, want %v", sent[0].To, want)
	}
	for _, a := range want {
		o, ok := sent[0].Opened[strings.ToLower(a)]
		if !ok || o.Body != m.Body || o.ICS != string(m.ICS) {
			t.Errorf("%s opens %+v (found %v), want the body and the ICS", a, o, ok)
		}
	}
	schemes := map[string]int{r.internal: int(gpa.InternalScheme), clearAddr: int(gpa.ClearScheme), pgpAddr: int(gpa.PGPMIMEScheme)}
	for a, s := range schemes {
		if sent[0].Schemes[a] != s {
			t.Errorf("scheme of %s = %d, want %d", a, sent[0].Schemes[a], s)
		}
	}
}

func TestSendToHundredRecipients(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	var to []mail.Addressee
	for i := range 100 {
		to = append(to, mail.Addressee{Email: fmt.Sprintf("g%03d@example.org", i), Recipient: mail.Recipient{Scheme: gpa.ClearScheme}})
	}
	j := &journal{}
	res := mail.Send(t.Context(), r.c, r.from, r.kr, to, m, "", j, clock)
	if res.Outcome != mail.OutcomeSent {
		t.Fatalf("Send = %+v, want sent", res)
	}
	sent := r.f.SentMail()
	if len(sent) != 1 || len(sent[0].To) != 100 {
		t.Fatalf("%d emails to %d recipients, want 1 to 100", len(sent), len(sent[0].To))
	}
	for _, a := range to {
		if o := sent[0].Opened[a.Email]; o.ICS != string(m.ICS) {
			t.Fatalf("%s opens ICS %q, want the ICS", a.Email, o.ICS)
		}
	}
	if drafted, sending := j.recorded(); len(drafted) != 1 || sending != 1 {
		t.Errorf("journal = drafted %v, sending %d; want one of each", drafted, sending)
	}
}

// A refusal before any call: not sent, no draft, no email.
func (r *rig) wantRefused(t *testing.T, res mail.Result) {
	t.Helper()
	if res.Outcome != mail.OutcomeNotSent || !errors.Is(res.Cause, api.ErrNotSent) {
		t.Fatalf("Send = %+v, want not sent wrapping ErrNotSent", res)
	}
	if n := len(r.tap.sent(http.MethodPost, "/mail/v4/messages")); n != 0 {
		t.Errorf("%d draft(s) created, want none", n)
	}
	if len(r.f.SentMail()) != 0 {
		t.Error("an email left")
	}
}

func TestSendRefusesDuplicateRecipients(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	clearRcp := mail.Recipient{Scheme: gpa.ClearScheme}
	for _, to := range [][]mail.Addressee{
		{{Email: "bob@example.org", Recipient: clearRcp}, {Email: "Bob@Example.org", Recipient: clearRcp}},
		{{Email: "bob@example.org", Recipient: clearRcp}, {Email: "mailto:bob@example.org", Recipient: clearRcp}},
	} {
		r.wantRefused(t, mail.Send(t.Context(), r.c, r.from, r.kr, to, m, "", &journal{}, clock))
	}
}

func TestSendRefusesNoRecipient(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	r.wantRefused(t, mail.Send(t.Context(), r.c, r.from, r.kr, nil, m, "", &journal{}, clock))
}

func TestAttachmentTypeFollowsMethod(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for i, method := range []string{"REPLY", "REQUEST", "CANCEL"} {
		for _, to := range []string{clearAddr, pgpAddr} {
			m := r.reply(t, to)
			m.Method = method
			if res := r.send(t, t.Context(), to, m, "", &journal{}); res.Outcome != mail.OutcomeSent {
				t.Fatalf("%s to %s: %+v", method, to, res)
			}
		}
		sent := r.f.SentMail()
		want := "text/calendar; method=" + method + "; charset=utf-8"
		for _, got := range sent[2*i : 2*i+2] {
			if got.ICSType != want {
				t.Errorf("%s: attachment type %q, want %q", method, got.ICSType, want)
			}
		}
	}
	before := len(r.f.SentMail())
	for _, method := range []string{"", "PUBLISH"} {
		m := r.reply(t, clearAddr)
		m.Method = method
		r.wantRefusedAfter(t, r.send(t, t.Context(), clearAddr, m, "", &journal{}), before)
	}
}

// wantRefusedAfter is wantRefused when emails already left: none more.
func (r *rig) wantRefusedAfter(t *testing.T, res mail.Result, before int) {
	t.Helper()
	if res.Outcome != mail.OutcomeNotSent || !errors.Is(res.Cause, api.ErrNotSent) || res.DraftID != "" {
		t.Fatalf("Send = %+v, want not sent wrapping ErrNotSent, no draft", res)
	}
	if len(r.f.SentMail()) != before {
		t.Error("an email left")
	}
}

// An internal guest sealed to another address's key must not open the email,
// even when a clear guest shares its package (whose clear keys open
// anything): the fake refuses the send 422, nothing leaves, the draft goes.
func TestSendRefusesRecipientSealedToAnotherKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, r.internal)
	wrong := r.to(t, r.internal)
	wrong[0].Recipient.Key = r.to(t, pgpAddr)[0].Recipient.Key // the PGP guest's key
	to := slices.Concat(wrong, r.to(t, clearAddr))
	res := mail.Send(t.Context(), r.c, r.from, r.kr, to, m, "", &journal{}, clock)
	var ae *api.Error
	if res.Outcome != mail.OutcomeNotSent || !errors.As(res.Cause, &ae) || ae.Status != http.StatusUnprocessableEntity {
		t.Fatalf("Send = %+v, want not sent, refused 422", res)
	}
	if sent := r.f.SentMail(); len(sent) != 0 {
		t.Fatalf("%d email(s) recorded, want none: %+v", len(sent), sent)
	}
	if res.DraftLeft {
		t.Error("the draft was left")
	}
}
