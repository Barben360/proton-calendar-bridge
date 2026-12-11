package service_test

// Answers to invitations end to end: a PUT over CalDAV on the account's own
// URL, its answers switch on, through the service to the fake Proton. Every
// outcome is read where a person would see it: the HTTP answer, the email
// that left, the attendee's status at Proton, the next GET, and
// answers.sealed (the intents and the activity).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/caldav"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

const (
	answerMe   = "pcbfake@proton.local"
	answerBoss = "boss@example.org"
	answerID   = "a1b2c3d4" // the account's local ID in its URL
	invUID     = "inv@x"
)

// oneLocal routes every request to one account, whatever the password.
type oneLocal struct{ svc *service.Local }

func (o oneLocal) Route(context.Context, string, string, string) (service.API, string, time.Duration, error) {
	return o.svc, answerID, 0, nil
}

func (oneLocal) AnswersOn(string) bool { return true }

// answerRig is a rig with the answers switch on, its CalDAV handler and the
// ordered log of the writes its service sent to Proton.
type answerRig struct {
	*rig
	h http.Handler

	mu     sync.Mutex
	writes []string
	// onSend, when set, handles the request that sends the REPLY's draft.
	onSend func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error)
	// on, when set, sees every other request first; nil, nil lets it go.
	on func(req *http.Request) (*http.Response, error)

	// waits gets the wait the worker of the unfinished answers asks for each
	// time it has nothing more to do now (0: none is unfinished); tick ends
	// that wait. The worker never moves by itself but at Serve's start and
	// after an answer.
	waits chan time.Duration
	tick  chan time.Time
}

func newAnswerRig(t *testing.T, seed func(f *protontest.Fake, cal string)) *answerRig {
	t.Helper()
	return startAnswerRig(t, newRig(t, protontest.Options{}, seed))
}

func startAnswerRig(t *testing.T, r *rig) *answerRig {
	t.Helper()
	a := &answerRig{rig: r}
	a.wire()
	a.start(t)
	if err := store.UpdateState(r.dirs.State, func(s *store.State) error { s.Answers = true; return nil }); err != nil {
		t.Fatal(err)
	}
	return a
}

// wire puts the rig's hooks on its service, before Serve.
func (a *answerRig) wire() {
	waits, tick := make(chan time.Duration, 256), make(chan time.Time)
	a.waits, a.tick = waits, tick
	a.svc.SetAnswerTimer(func(d time.Duration) <-chan time.Time {
		waits <- d
		return tick
	})
	a.h = caldav.Handler(oneLocal{a.svc}, caldav.Options{})
	a.tr.set(a.roundTrip)
}

// isSend reports whether req is the send of a draft.
func isSend(req *http.Request) bool {
	id, ok := strings.CutPrefix(req.URL.Path, "/mail/v4/messages/")
	return ok && req.Method == http.MethodPost && !strings.Contains(id, "/")
}

func (a *answerRig) roundTrip(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
	name := ""
	switch p := req.URL.Path; {
	case isSend(req):
		name = "send"
	case req.Method == http.MethodPut && strings.HasSuffix(p, "/upgrade"):
		name = "upgrade"
	case req.Method == http.MethodPut && strings.Contains(p, "/attendees/"):
		name = "attendees"
	case req.Method == http.MethodPut && strings.HasSuffix(p, "/personal"):
		name = "personal"
	}
	a.mu.Lock()
	if name != "" {
		a.writes = append(a.writes, name)
	}
	on, onSend := a.on, a.onSend
	a.mu.Unlock()
	if name == "send" && onSend != nil {
		return onSend(req, send)
	}
	if name != "send" && on != nil {
		if res, err := on(req); res != nil || err != nil {
			return res, err
		}
	}
	return send()
}

func (a *answerRig) hook(onSend func(*http.Request, func() (*http.Response, error)) (*http.Response, error), on func(*http.Request) (*http.Response, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onSend, a.on = onSend, on
}

func (a *answerRig) order() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.writes)
}

// protonSays is an answer of Proton's made up by a test.
func protonSays(req *http.Request, status, code int) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"Code":` + strconv.Itoa(code) + `,"Error":"no"}`))}
}

// url is the invitation's, on the account's own URLs.
func (a *answerRig) url() string { return caldavURL("", answerID, a.cal, invUID+".ics") }

// do sends a request over CalDAV, hdr as name, value pairs.
func (a *answerRig) do(ctx context.Context, method, url string, body []byte, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, url, bytes.NewReader(body)).WithContext(ctx)
	req.SetBasicAuth("user", "password")
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "text/calendar; charset=utf-8")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec
}

func (a *answerRig) putDAV(t *testing.T, body []byte, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	return a.do(t.Context(), http.MethodPut, a.url(), body, hdr...)
}

func (a *answerRig) get(t *testing.T) []byte {
	t.Helper()
	rec := a.do(t.Context(), http.MethodGet, a.url(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	return rec.Body.Bytes()
}

// wantAnswer: status, and the pcb precondition code in the body ("" for an
// empty body).
func wantAnswer(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != status || (code == "" && body != "") || (code != "" && !strings.Contains(body, "<pcb:"+code+" ")) {
		t.Fatalf("answered %d %q, want %d with %q", rec.Code, body, status, code)
	}
}

func (e *env) answers() *store.Answers {
	return store.NewAnswers(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
}

func (e *env) answerLog(t *testing.T) store.AnswerLog {
	t.Helper()
	log, err := e.answers().Load()
	if err != nil {
		t.Fatal(err)
	}
	return log
}

// wantLog: the one intent left is at step ("" for no intent), and the
// activity is of kinds, oldest first.
func (e *env) wantLog(t *testing.T, step store.AnswerStep, kinds ...store.ActivityKind) store.AnswerIntent {
	t.Helper()
	log := e.answerLog(t)
	var got []store.ActivityKind
	for _, a := range log.Activity {
		got = append(got, a.Kind)
		if a.At.IsZero() || a.Title == "" || a.Counterparty == "" {
			t.Errorf("activity %+v lacks its time, title or counterparty", a)
		}
	}
	if !slices.Equal(got, kinds) {
		t.Errorf("activity %v, want %v", got, kinds)
	}
	if step == "" {
		if len(log.Intents) != 0 {
			t.Fatalf("intents left: %+v", log.Intents)
		}
		return store.AnswerIntent{}
	}
	if len(log.Intents) != 1 || log.Intents[0].Step != step {
		t.Fatalf("intents %+v, want one at %s", log.Intents, step)
	}
	return log.Intents[0]
}

// statuses are the attendee calls' statuses, in order.
func (a *answerRig) statuses() []int {
	out := []int{}
	for _, c := range a.f.AttendeeCalls() {
		out = append(out, c.Status)
	}
	return out
}

func (a *answerRig) wantNothingRecorded(t *testing.T) {
	t.Helper()
	if c := a.f.AttendeeCalls(); len(c) != 0 {
		t.Errorf("attendee calls %+v, want none", c)
	}
}

func meAttendee(partstat string) string {
	return "ATTENDEE;PARTSTAT=" + partstat + ";X-PM-TOKEN=tokme:mailto:" + answerMe
}

const bossAttendee = "ATTENDEE;PARTSTAT=ACCEPTED;X-PM-TOKEN=tokboss:mailto:" + answerBoss

// invitation is an external organizer's, unanswered, who is also listed as
// an attendee (E20 15.1).
func invitation() protontest.Event {
	return protontest.Event{UID: invUID, Start: base, End: base + 3600, Color: green, Author: answerBoss,
		Notifications: []protontest.Notification{{Type: 1, Trigger: "-PT30M"}},
		Card: card(invUID, "Board review", base, "SEQUENCE:1", "ORGANIZER;CN=Boss:mailto:"+answerBoss,
			bossAttendee, meAttendee("NEEDS-ACTION"))}
}

func seedInvitation(id *string, change ...func(*protontest.Event)) func(*protontest.Fake, string) {
	return func(f *protontest.Fake, cal string) {
		e := invitation()
		for _, c := range change {
			c(&e)
		}
		got := f.AddEvent(cal, e)
		if id != nil {
			*id = got
		}
	}
}

func autoAdded(e *protontest.Event) { e.AddressKeyPacket = true }

// partstat is data, as served, with the account's PARTSTAT from made to.
func partstat(t *testing.T, data []byte, from, to string) []byte {
	t.Helper()
	return edit(t, data, "PARTSTAT="+from+":mailto:"+answerMe, "PARTSTAT="+to+":mailto:"+answerMe)
}

// pendingIntent is an unfinished "accepted" to the invitation, at step.
func (a *answerRig) pendingIntent(t *testing.T, step store.AnswerStep) {
	t.Helper()
	in := store.AnswerIntent{ID: "earlier", CalendarID: a.cal, EventID: "row", UID: invUID, Answer: "accepted", Sequence: 1,
		AttendeeID: "att", From: answerMe, To: answerBoss, Title: "Board review", DraftID: "draft", Step: step,
		Created: t0, SendAt: t0, NextTry: t0.Add(10 * time.Minute)}
	if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { log.Intents = append(log.Intents, in); return nil }); err != nil {
		t.Fatal(err)
	}
}

// Accepting an external organizer's invitation: one REPLY leaves, then the
// account's attendee alone is accepted, and the next GET shows it. A plan
// that holds nothing but the answer runs.
func TestAnswerAcceptedExternal(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	before := a.object(t, invUID)

	rec := a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "If-Match", before.ETag)
	wantAnswer(t, rec, http.StatusNoContent, "")
	if e := rec.Header().Get("ETag"); e != "" {
		t.Errorf("ETag %q on the answer, want none: the client reads the object again", e)
	}
	sent := a.f.SentMail()
	if len(sent) != 1 || sent[0].From != answerMe || !slices.Equal(sent[0].To, []string{answerBoss}) {
		t.Fatalf("sent %+v, want one reply from the account to the organizer", sent)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "METHOD:REPLY\r\n", "UID:"+invUID+"\r\n", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+answerMe+"\r\n")
	lacks(t, "the reply", []byte(sent[0].ICS), "X-PM-PROTON-REPLY")
	calls := a.f.AttendeeCalls()
	if len(calls) != 1 || calls[0].EventID != id || calls[0].Status != 3 || calls[0].UpdateTime != a.clk.Now().Unix() {
		t.Errorf("attendee calls %+v, want the account's accepted now", calls)
	}
	if o := a.order(); !slices.Equal(o, []string{"send", "attendees"}) {
		t.Errorf("writes in order %v, want the reply then the status", o)
	}
	after := a.get(t)
	contains(t, "the next GET", after, "PARTSTAT=ACCEPTED:mailto:"+answerMe)
	if a.object(t, invUID).ETag == before.ETag {
		t.Error("the ETag did not change")
	}
	a.wantLog(t, "", store.ActivityReplySent)
	if s := a.logs.String(); strings.Contains(s, answerBoss) || strings.Contains(s, "Board review") {
		t.Errorf("the log names the organizer or the event:\n%s", s)
	}
}

// A Proton organizer's auto-added row is upgraded first, then the reply
// leaves, marked as a Proton reply, then the status. The row's pin moves to
// the packets pcb sent, so that a later write is not told the packets
// changed.
func TestAnswerProtonOrganizerUpgrades(t *testing.T) {
	t.Parallel()
	var id string
	r := newRig(t, protontest.Options{}, func(f *protontest.Fake, cal string) {
		f.AddUser("organizer", "organizer-password") //gitleaks:allow a fake account's throwaway password
		e := invitation()
		e.AddressKeyPacket = true
		e.Card = strings.ReplaceAll(e.Card, answerBoss, "organizer@proton.local")
		id = f.AddEvent(cal, e)
	})
	a := startAnswerRig(t, r)
	pin := a.pins(t, id)[id]
	if pin.Address == "" {
		t.Fatalf("precondition: pin %+v, want an AddressKeyPacket", pin)
	}
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	if o := a.order(); !slices.Equal(o, []string{"upgrade", "send", "attendees"}) {
		t.Errorf("writes in order %v, want the upgrade, the reply, the status", o)
	}
	sent := a.f.SentMail()
	if len(sent) != 1 || !slices.Equal(sent[0].To, []string{"organizer@proton.local"}) {
		t.Fatalf("sent %+v, want one reply", sent)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "X-PM-PROTON-REPLY:true\r\n", "PARTSTAT=ACCEPTED")
	rows := a.proton(t, invUID)
	if now := cache.PinOf(rows[0].Raw); now.Address != "" || now.Shared == "" || !a.pins(t, id)[id].Same(now) {
		t.Errorf("pin %+v, the row's packets %+v: want the pin moved to the upgraded row", a.pins(t, id)[id], now)
	}

	rec := a.putDAV(t, edit(t, a.get(t), "TRIGGER:-PT30M", "TRIGGER:-PT10M"))
	wantAnswer(t, rec, http.StatusNoContent, "")
	if n := len(a.f.PersonalCalls()); n != 1 || len(a.f.SentMail()) != 1 {
		t.Errorf("%d personal calls and %d emails after an alarm change, want 1 and still 1", n, len(a.f.SentMail()))
	}
}

// Review Focus 4: an invitation sent to a second address of the account is
// answered from that address.
func TestReplyFromInvitedAlias(t *testing.T) {
	t.Parallel()
	const alias = "alias@proton.local"
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddAddress(f.Username, alias)
		e := invitation()
		e.Card = strings.ReplaceAll(e.Card, answerMe, alias)
		f.AddEvent(cal, e)
	})
	body := edit(t, a.get(t), "PARTSTAT=NEEDS-ACTION:mailto:"+alias, "PARTSTAT=TENTATIVE:mailto:"+alias)
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	sent := a.f.SentMail()
	if len(sent) != 1 || sent[0].From != alias {
		t.Fatalf("sent %+v, want one reply from %s", sent, alias)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "ATTENDEE;PARTSTAT=TENTATIVE:mailto:"+alias+"\r\n")
	if s := a.statuses(); !slices.Equal(s, []int{events.StatusTentative}) {
		t.Errorf("statuses %v, want tentative", s)
	}
}

// Proton refuses the send: 502, nothing recorded, the draft deleted, and
// the answer dropped, so that answering again starts over and sends.
func TestAnswerReplyNotSent(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	var draft string
	a.hook(func(req *http.Request, _ func() (*http.Response, error)) (*http.Response, error) {
		draft = strings.TrimPrefix(req.URL.Path, "/mail/v4/messages/")
		return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
	}, nil)
	wantAnswer(t, a.putDAV(t, body), http.StatusBadGateway, "reply-not-sent")
	a.wantNothingRecorded(t)
	if st, err := mail.DraftState(t.Context(), api.New(a.f.Login(t, a.f.Username), api.Options{BaseURL: a.f.URL}), draft); err != nil || st != mail.StateGone {
		t.Errorf("the draft reads %v, %v; want it deleted", st, err)
	}
	a.wantLog(t, "", store.ActivityReplyNotSent)
	contains(t, "the object", a.get(t), "PARTSTAT=NEEDS-ACTION:mailto:"+answerMe)

	a.hook(nil, nil)
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails after answering again, want 1", n)
	}
	a.wantLog(t, "", store.ActivityReplyNotSent, store.ActivityReplySent)
}

// A refused draft that Proton will not delete either is named in the log
// and the activity, without the address or the title in the log.
func TestAnswerDraftLeftIsLogged(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(func(req *http.Request, _ func() (*http.Response, error)) (*http.Response, error) {
		return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
	}, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/mail/v4/messages/delete" {
			return protonSays(req, http.StatusUnprocessableEntity, 2002), nil
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusBadGateway, "reply-not-sent")
	if s := a.logs.String(); !strings.Contains(s, "draft_left=true") || strings.Contains(s, answerBoss) || strings.Contains(s, "Board review") {
		t.Errorf("the log does not name the draft left, or names the event:\n%s", s)
	}
	if log := a.answerLog(t); len(log.Activity) != 1 || !strings.Contains(log.Activity[0].Detail, "draft is still in Proton Mail") {
		t.Errorf("activity %+v, want the draft left named", log.Activity)
	}
}

// Any failure before the email leaves nothing behind: 502, no email, no
// status, no intent; the next PUT answers.
func TestAnswerFailsBeforeTheEmail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		hits   func(req *http.Request) bool
		status int
		writes []string // the calls made before the failure, itself included
	}{
		{"the recipient lookup", isLookup, http.StatusUnprocessableEntity, nil},
		{"the upgrade refused", func(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/upgrade") }, http.StatusUnprocessableEntity, []string{"upgrade"}},
		{"the upgrade unanswered", func(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/upgrade") }, http.StatusBadGateway, []string{"upgrade"}},
		{"the draft refused", func(req *http.Request) bool {
			return req.Method == http.MethodPost && req.URL.Path == "/mail/v4/messages"
		}, http.StatusUnprocessableEntity, []string{"upgrade"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil, autoAdded))
			body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
			hit := false
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if !tc.hits(req) {
					return nil, nil
				}
				hit = true
				return protonSays(req, tc.status, 2001), nil
			})
			wantAnswer(t, a.putDAV(t, body), http.StatusBadGateway, "reply-not-sent")
			if !hit {
				t.Fatal("the failing call was never made")
			}
			if o := a.order(); !slices.Equal(o, tc.writes) {
				t.Errorf("writes %v, want %v and nothing after the failure", o, tc.writes)
			}
			a.wantNothingRecorded(t)
			if n := len(a.f.SentMail()); n != 0 {
				t.Errorf("%d emails left", n)
			}
			a.wantLog(t, "", store.ActivityReplyNotSent)

			a.hook(nil, nil)
			wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
			if n := len(a.f.SentMail()); n != 1 {
				t.Errorf("%d emails after answering again, want 1", n)
			}
		})
	}
}

// An upgrade whose answer was lost although Proton applied it: 502, and the
// next PUT plans from the upgraded row, without upgrading it again.
func TestAnswerAfterAnUpgradeThatApplied(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil, autoAdded))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	a.tr.set(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/upgrade") {
			return a.roundTrip(req, send)
		}
		if res, err := send(); err == nil {
			_ = res.Body.Close()
		}
		return nil, errReset
	})
	wantAnswer(t, a.putDAV(t, body), http.StatusBadGateway, "reply-not-sent")
	a.tr.set(a.roundTrip)
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.UpgradeCalls()); n != 1 {
		t.Errorf("%d upgrades, want the first one only", n)
	}
	if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{3}) {
		t.Errorf("%d emails, statuses %v; want one, accepted", len(a.f.SentMail()), a.statuses())
	}
}

// The send's answer is lost and the draft cannot be read back: 504, nothing
// recorded, the intent kept at sending for a later check.
func TestAnswerOutcomeUnknown504(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(func(*http.Request, func() (*http.Response, error)) (*http.Response, error) { return nil, errReset },
		func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/mail/v4/messages/") {
				return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
			}
			return nil, nil
		})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusGatewayTimeout, "reply-outcome-unknown")
	a.wantNothingRecorded(t)
	in := a.wantLog(t, store.StepSending, store.ActivityReplyOutcomeUnknown)
	if in.DraftID == "" || !in.SendAt.Equal(a.clk.Now()) || !in.NextTry.Equal(a.clk.Now().Add(30*time.Second)) || in.Attempts != 0 {
		t.Errorf("intent %+v, want its draft, its send time and a try in 30 s", in)
	}
	if n := a.f.Calls(http.MethodPut, "/mail/v4/messages/delete"); n != 0 {
		t.Errorf("%d deletes of a draft that may have been sent", n)
	}
}

// A send whose answer is lost but that left is found sent at once: 204.
func TestAnswerSendAnswerLost(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if res, err := send(); err == nil {
			_ = res.Body.Close()
		}
		return nil, errReset
	}, nil)
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "DECLINED")), http.StatusNoContent, "")
	if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{2}) {
		t.Errorf("%d emails, statuses %v; want one, declined", len(a.f.SentMail()), a.statuses())
	}
	a.wantLog(t, "", store.ActivityReplySent)
}

// A send that outlives its budget is still read back at once, on a budget of
// its own: the reply left, so the answer is recorded and not sent again.
func TestAnswerSendPastItsBudgetIsReadBack(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.svc.SetAnswerSendBudget(3 * time.Second)
	a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if res, err := send(); err == nil {
			_ = res.Body.Close()
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}, nil)
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{3}) {
		t.Errorf("%d emails, statuses %v; want one, accepted", len(a.f.SentMail()), a.statuses())
	}
	a.wantLog(t, "", store.ActivityReplySent)
}

// The email left and the status write fails: 204, the intent kept at sent
// with everything a later try needs, alarm changes included.
func TestAnswerStatusWriteFails204(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/attendees/") {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		}
		return nil, nil
	})
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
	if !in.NextTry.Equal(a.clk.Now().Add(30 * time.Second)) {
		t.Errorf("next try %v, want in 30 s", in.NextTry)
	}
	end := time.Unix(base+3600, 0)
	if in.EventID != id || in.AttendeeID == "" || in.UID != invUID || in.CalendarID != a.cal || in.Answer != "accepted" ||
		in.Sequence != 1 || in.Previous != 0 || in.From != answerMe || in.To != answerBoss || in.Title != "Board review" ||
		!in.Created.Equal(a.clk.Now()) || !in.Ends.Equal(end) || in.NoReply || in.Upgrade || in.ProtonOrganizer {
		t.Errorf("intent %+v lacks what a later try needs", in)
	}
	if len(in.Alarms) != 1 || in.Alarms[0].EventID != id || string(in.Alarms[0].Notifications) != `[{"Type":1,"Trigger":"-PT10M"}]` {
		t.Errorf("alarms %+v, want the PUT's", in.Alarms)
	}

	// The client saves once more with another reminder while the status is
	// pending: nothing is sent, and the last reminder is the one kept.
	again := edit(t, body, "TRIGGER:-PT10M", "TRIGGER:-PT5M")
	wantAnswer(t, a.putDAV(t, again), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails after the same answer, want still 1", n)
	}
	in = a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
	if len(in.Alarms) != 1 || string(in.Alarms[0].Notifications) != `[{"Type":1,"Trigger":"-PT5M"}]` {
		t.Errorf("alarms %+v, want the last PUT's", in.Alarms)
	}
}

// The status write's answer is lost although Proton applied it: the rows
// read back show the answer, so nothing is left to do.
func TestAnswerStatusAnswerLost(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.tr.set(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		res, err := a.roundTrip(req, send)
		if strings.Contains(req.URL.Path, "/attendees/") && err == nil {
			_ = res.Body.Close()
			return nil, errReset
		}
		return res, err
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	a.wantLog(t, "", store.ActivityReplySent)
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
}

// Proton answers the status write 200 without keeping it: not recorded.
func TestAnswerStatusNotKeptStaysPending(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/attendees/") {
			return protonSays(req, http.StatusOK, 1000), nil
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
}

// A plan with an answer and an alarm change runs both, the alarms last.
func TestAnswerWithAlarmChange(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if o := a.order(); !slices.Equal(o, []string{"send", "attendees", "personal"}) {
		t.Errorf("writes in order %v, want the reply, the status, the alarms", o)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe, "TRIGGER:-PT10M\r\n")
	if c := a.f.PersonalCalls(); len(c) != 1 || string(c[0].Body["Color"]) != `"`+green+`"` {
		t.Errorf("personal calls %+v, want one with the row's colour", c)
	}
	a.wantLog(t, "", store.ActivityReplySent)
}

// Alarms that Proton refuses after the answer was recorded are kept for a
// later try, the answer's own success told to the client.
func TestAnswerAlarmsFailStaysPending(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/personal") {
			return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
		}
		return nil, nil
	})
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "TRIGGER:-PT30M", "TRIGGER:-PT10M")
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); len(in.Alarms) != 1 {
		t.Errorf("alarms %+v, want the PUT's kept", in.Alarms)
	}
}

// At most 20 replies an hour: the 21st is 429, told how long until the
// oldest is an hour old, and sends nothing; then one more passes. An answer
// without an email is not counted and not refused.
func TestAnswerRateLimit(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.svc.AnswersSent(19, a.clk.Now())
	a.clk.advance(10 * time.Minute)
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")

	a.clk.advance(10 * time.Minute)
	decline := partstat(t, a.get(t), "ACCEPTED", "DECLINED")
	rec := a.putDAV(t, decline)
	wantAnswer(t, rec, http.StatusTooManyRequests, "too-many-answers")
	if got := rec.Header().Get("Retry-After"); got != "2400" {
		t.Errorf("Retry-After %q, want 2400: the 19 oldest are 20 minutes old", got)
	}
	if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{3}) {
		t.Errorf("%d emails, statuses %v; want the 20th answer's alone", len(a.f.SentMail()), a.statuses())
	}
	a.wantLog(t, "", store.ActivityReplySent)

	quiet := edit(t, partstat(t, a.get(t), "ACCEPTED", "TENTATIVE"), "PARTSTAT=TENTATIVE", "SCHEDULE-AGENT=CLIENT;PARTSTAT=TENTATIVE")
	wantAnswer(t, a.putDAV(t, quiet), http.StatusNoContent, "")

	a.clk.advance(40*time.Minute - time.Second)
	decline = partstat(t, a.get(t), "TENTATIVE", "DECLINED")
	wantAnswer(t, a.putDAV(t, decline), http.StatusTooManyRequests, "too-many-answers")
	a.clk.advance(time.Second)
	wantAnswer(t, a.putDAV(t, decline), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 2 {
		t.Errorf("%d emails once the hour passed, want 2", n)
	}
}

// The same answer again while the first is unfinished: 204 once its email
// left, 504 at any earlier step, and no email either way.
func TestAnswerEqualInFlightSendsNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		step   store.AnswerStep
		status int
		code   string
	}{
		{store.StepSent, http.StatusNoContent, ""},
		{store.StepSending, http.StatusGatewayTimeout, "reply-outcome-unknown"},
		{store.StepDrafted, http.StatusGatewayTimeout, "reply-outcome-unknown"},
		{store.StepPrepared, http.StatusGatewayTimeout, "reply-outcome-unknown"},
	} {
		t.Run(string(tc.step), func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil))
			a.pendingIntent(t, tc.step)
			a.svc.AnswersSent(20, a.clk.Now()) // it sends nothing: the rate does not apply
			wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), tc.status, tc.code)
			if o := a.order(); len(o) != 0 {
				t.Errorf("writes %v, want none", o)
			}
			a.wantLog(t, tc.step)
		})
	}
}

// What is not the same answer, although its PARTSTAT is: to a newer version
// of the event, from another address, or with an email where the first had
// none. It is never told "done" on the first one's account.
func TestAnswerEqualPartstatIsNotEnough(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*store.AnswerIntent){
		"an older version of the event": func(in *store.AnswerIntent) { in.Sequence = 0 },
		"another address":               func(in *store.AnswerIntent) { in.From = "other@proton.local" },
		"recorded without an email":     func(in *store.AnswerIntent) { in.NoReply = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, protontest.Options{}, seedInvitation(nil))
			r.svc.SetPreSendBudget(time.Second)
			a := startAnswerRig(t, r)
			a.pendingIntent(t, store.StepSent)
			if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { change(&log.Intents[0]); return nil }); err != nil {
				t.Fatal(err)
			}
			wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusServiceUnavailable, "answer-in-flight")
		})
	}
}

// A different answer while the first is unfinished waits for the pre-send
// budget, then 503 with the wait until the first's next try; nothing is
// sent.
func TestAnswerDifferentInFlight503(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, seedInvitation(nil))
	r.svc.SetPreSendBudget(time.Second)
	a := startAnswerRig(t, r)
	a.pendingIntent(t, store.StepSending)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "DECLINED")
	began := time.Now()
	rec := a.putDAV(t, body)
	wantAnswer(t, rec, http.StatusServiceUnavailable, "answer-in-flight")
	if d := time.Since(began); d < time.Second {
		t.Errorf("answered after %v, want the budget waited", d)
	}
	if got := rec.Header().Get("Retry-After"); got != "600" {
		t.Errorf("Retry-After %q, want 600: the first's next try", got)
	}
	a.clk.advance(9*time.Minute + 50*time.Second)
	if got := a.putDAV(t, body).Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After %q 10 s before the next try, want at least 30", got)
	}
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
	a.wantLog(t, store.StepSending)
}

// An answer to another event holds the account's turn past the budget: the
// one waiting is told to come back, and sends nothing.
func TestAnswerTurnTaken503(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, seedInvitation(nil))
	r.svc.SetPreSendBudget(time.Second)
	a := startAnswerRig(t, r)
	release, err := a.svc.HoldAnswers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	rec := a.putDAV(t, body)
	wantAnswer(t, rec, http.StatusServiceUnavailable, "answer-in-flight")
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After %q, want 30", got)
	}
	release()
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
}

// during runs the PUT of first, holds its send, starts the PUT of second,
// lets the send go once second is being planned (it holds the calendar's
// lock from its refresh to its plan, and first needs that lock to record its
// status: second is planned before first settles), and returns both answers.
func (a *answerRig) during(t *testing.T, first, second []byte) (one, two *httptest.ResponseRecorder) {
	t.Helper()
	sending, refreshed, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once, onceRefresh sync.Once
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		once.Do(func() { close(sending); <-release })
		return send()
	}, func(req *http.Request) (*http.Response, error) {
		select {
		case <-sending:
			if a.isReadBack(req) {
				onceRefresh.Do(func() { close(refreshed) })
			}
		default:
		}
		return nil, nil
	})
	var wg sync.WaitGroup
	wg.Go(func() { one = a.putDAV(t, first) })
	await(t, sending, "the first answer's send")
	wg.Go(func() { two = a.putDAV(t, second) })
	await(t, refreshed, "the second answer's refresh")
	close(release)
	wg.Wait()
	return one, two
}

func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(waitLimit):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A client that repeats its PUT while the first is still being answered (its
// own time-out, usually) sends no second email: the repeat was planned on
// the unanswered row, and finds the answer recorded when its turn comes.
func TestAnswerRepeatedWhileRunningSendsOnce(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	one, two := a.during(t, body, body)
	wantAnswer(t, one, http.StatusNoContent, "")
	wantAnswer(t, two, http.StatusNoContent, "")
	if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{3}) {
		t.Errorf("%d emails, statuses %v; want one of each", len(a.f.SentMail()), a.statuses())
	}
	a.wantLog(t, "", store.ActivityReplySent)
}

// The first answer is recorded at Proton but the cache cannot store it: a
// repeat that was waiting for its turn reads Proton's rows, finds the answer
// there and sends no second email.
func TestAnswerRepeatedAfterACacheFailureSendsOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, seedInvitation(nil))
	var failed atomic.Bool
	r.svc.SetWriteFault(func(stage string) error {
		if stage == "store" && failed.CompareAndSwap(false, true) {
			return errors.New("disk I/O error")
		}
		return nil
	})
	a := startAnswerRig(t, r)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	one, two := a.during(t, body, body)
	wantAnswer(t, one, http.StatusNoContent, "")
	wantAnswer(t, two, http.StatusNoContent, "")
	if !failed.Load() {
		t.Fatal("precondition: the cache never failed")
	}
	if o := a.order(); len(a.f.SentMail()) != 1 || !slices.Equal(o, []string{"send", "attendees"}) {
		t.Errorf("%d emails, writes %v; want one answer", len(a.f.SentMail()), o)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
}

// queued starts n PUTs of body while another answer holds the account's
// turn, and returns once each is planned and waiting. Its result lets them
// run, after before (nil for nothing), and returns their statuses, sorted.
func (a *answerRig) queued(t *testing.T, n int, body []byte) func(before func()) []int {
	t.Helper()
	release, err := a.svc.HoldAnswers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		refreshed := make(chan struct{})
		var once sync.Once
		a.hook(nil, func(req *http.Request) (*http.Response, error) {
			if a.isReadBack(req) {
				once.Do(func() { close(refreshed) })
			}
			return nil, nil
		})
		wg.Go(func() { codes[i] = a.putDAV(t, body).Code })
		await(t, refreshed, "a PUT's refresh")
		// The PUT holds the calendar's lock from its refresh to its plan.
		unlock, err := a.svc.LockCalendar(t.Context(), a.cal)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
	}
	a.hook(nil, nil)
	return func(before func()) []int {
		if before != nil {
			before()
		}
		release()
		wg.Wait()
		slices.Sort(codes)
		return codes
	}
}

// Two answers planned on the auto-added row before either runs: the first
// upgrades the row, then its email is refused. The second finds the row
// upgraded: it does not upgrade it again, and its email leaves.
func TestAnswerAfterARefusedOneDoesNotUpgradeAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, func(f *protontest.Fake, cal string) {
		f.AddUser("organizer", "organizer-password") //gitleaks:allow a fake account's throwaway password
		e := invitation()
		e.AddressKeyPacket = true
		e.Card = strings.ReplaceAll(e.Card, answerBoss, "organizer@proton.local")
		f.AddEvent(cal, e)
	})
	a := startAnswerRig(t, r)
	run := a.queued(t, 2, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
	codes := run(func() {
		var refused atomic.Bool
		a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
			if refused.CompareAndSwap(false, true) {
				return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
			}
			return send()
		}, nil)
	})
	if !slices.Equal(codes, []int{http.StatusNoContent, http.StatusBadGateway}) {
		t.Errorf("answered %v, want the first 502 and the second 204", codes)
	}
	if o := a.order(); !slices.Equal(o, []string{"upgrade", "send", "send", "attendees"}) {
		t.Errorf("writes in order %v, want one upgrade, the refused send, the second answer", o)
	}
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	a.wantLog(t, "", store.ActivityReplyNotSent, store.ActivityReplySent)
}

// The rows cannot be read again, or stored, once the answer's turn comes:
// nothing is sent and no intent is left, whatever the PUT was planned on.
func TestAnswerRefreshFailsSendsNothing(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"read", "store"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, protontest.Options{}, seedInvitation(nil))
			var failing atomic.Bool
			r.svc.SetWriteFault(func(stage string) error {
				if what == "store" && stage == "refresh" && failing.Load() {
					return errors.New("disk I/O error")
				}
				return nil
			})
			a := startAnswerRig(t, r)
			run := a.queued(t, 1, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
			codes := run(func() {
				failing.Store(true)
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					if what == "read" && a.isReadBack(req) {
						return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
					}
					return nil, nil
				})
			})
			if !slices.Equal(codes, []int{http.StatusServiceUnavailable}) {
				t.Errorf("answered %v, want 503", codes)
			}
			if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
				t.Errorf("writes %v, %d emails; want none", o, len(a.f.SentMail()))
			}
			a.wantLog(t, "")
		})
	}
}

// Proton serves the row under another packet than the one first seen by the
// time the answer runs. The answer sends no part, so it goes through, but
// its upgrade of that row does not make the packets trusted.
func TestAnswerDoesNotTrustASubstitutedPacket(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id, autoAdded))
	first := a.pins(t, id)[id]
	run := a.queued(t, 1, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
	codes := run(func() {
		e := invitation()
		autoAdded(&e)
		a.f.UpdateEvent(a.cal, id, e) // the same content under another session key
		if now := cache.PinOf(a.proton(t, invUID)[0].Raw); now.Same(first) {
			t.Fatal("precondition: the packet did not change")
		}
	})
	if !slices.Equal(codes, []int{http.StatusNoContent}) {
		t.Errorf("answered %v, want 204", codes)
	}
	if o := a.order(); !slices.Equal(o, []string{"upgrade", "send", "attendees"}) {
		t.Errorf("writes in order %v", o)
	}
	if got := a.pins(t, id)[id]; !got.Same(first) {
		t.Errorf("pin %+v, want the first seen %+v", got, first)
	}
}

// A repeat of an answer already recorded needs no email, so the organizer's
// keys failing to read do not fail it.
func TestAnswerRepeatedNeedsNoLookup(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	run := a.queued(t, 2, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
	var lookups atomic.Int32
	codes := run(func() {
		a.hook(nil, func(req *http.Request) (*http.Response, error) {
			if isLookup(req) && lookups.Add(1) > 1 {
				return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
			}
			return nil, nil
		})
	})
	if !slices.Equal(codes, []int{http.StatusNoContent, http.StatusNoContent}) || lookups.Load() != 2 {
		t.Errorf("answered %v after %d lookups, want 204 twice after 2", codes, lookups.Load())
	}
	a.wantLog(t, "", store.ActivityReplySent)
}

// The organizer changed between the PUT and its turn: the keys read are
// another person's. 412, nothing sent: the client reads the event again.
func TestAnswerOrganizerChangedSendsNothing(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	run := a.queued(t, 1, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
	codes := run(func() {
		e := invitation()
		e.Card = strings.ReplaceAll(e.Card, answerBoss, "other@example.org")
		a.f.UpdateEvent(a.cal, id, e)
	})
	if !slices.Equal(codes, []int{http.StatusPreconditionFailed}) {
		t.Errorf("answered %v, want 412", codes)
	}
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
	a.wantLog(t, "")
}

// The organizer changes when the event is while the answer waits for its
// turn: the person answered another meeting. 412, nothing sent, nothing left
// to resume. A change of time counts without a higher SEQUENCE too.
func TestAnswerToAnEventChangedMeanwhileIs412(t *testing.T) {
	t.Parallel()
	const rule = "SEQUENCE:1\r\nRRULE:FREQ=WEEKLY;COUNT=4"
	move := func(e *protontest.Event, by int64) {
		e.Start, e.End = e.Start+by, e.End+by
		e.Card = strings.NewReplacer("DTSTART:"+stamp(base), "DTSTART:"+stamp(e.Start), "DTEND:"+stamp(base+3600), "DTEND:"+stamp(e.End)).Replace(e.Card)
	}
	for name, change := range map[string]func(*protontest.Event){
		"moved, a higher SEQUENCE": func(e *protontest.Event) {
			move(e, day)
			e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1)
		},
		"a higher SEQUENCE alone":  func(e *protontest.Event) { e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:2", 1) },
		"moved, the same SEQUENCE": func(e *protontest.Event) { move(e, day) },
		"longer, the same SEQUENCE": func(e *protontest.Event) {
			e.End += 3600
			e.Card = strings.Replace(e.Card, "DTEND:"+stamp(base+3600), "DTEND:"+stamp(e.End), 1)
		},
		"made a series, the same SEQUENCE": func(e *protontest.Event) {
			e.RRule = "FREQ=WEEKLY;COUNT=4"
			e.Card = strings.Replace(e.Card, "SEQUENCE:1", rule, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id, autoAdded))
			run := a.queued(t, 1, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
			codes := run(func() {
				e := invitation()
				autoAdded(&e)
				change(&e)
				a.f.UpdateEvent(a.cal, id, e)
			})
			if !slices.Equal(codes, []int{http.StatusPreconditionFailed}) {
				t.Errorf("answered %v, want 412", codes)
			}
			if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 || a.f.Calls(http.MethodPost, "/mail/v4/messages") != 0 {
				t.Errorf("writes %v, %d emails; want none, and no draft", o, len(a.f.SentMail()))
			}
			a.wantLog(t, "")
		})
	}
}

// A change that leaves the meeting as it was does not refuse the answer that
// waited.
func TestAnswerSurvivesAnUnrelatedChange(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*protontest.Event){
		"the alarms": func(e *protontest.Event) {
			e.Notifications = []protontest.Notification{{Type: 1, Trigger: "-PT5M"}}
		},
		"the colour": func(e *protontest.Event) { e.Color = "#EC3E7C" },
		"another attendee's status": func(e *protontest.Event) {
			e.Card = strings.Replace(e.Card, bossAttendee, strings.Replace(bossAttendee, "ACCEPTED", "TENTATIVE", 1), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			was := a.object(t, invUID).ETag
			run := a.queued(t, 1, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
			codes := run(func() {
				e := invitation()
				change(&e)
				a.f.UpdateEvent(a.cal, id, e)
			})
			if !slices.Equal(codes, []int{http.StatusNoContent}) {
				t.Errorf("answered %v, want 204", codes)
			}
			if a.object(t, invUID).ETag == was || len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{3}) {
				t.Errorf("%d emails, statuses %v; want one, accepted", len(a.f.SentMail()), a.statuses())
			}
		})
	}
}

// An answer that names no version a client saw (the background steps', an
// agent's) is given to the event as it is.
func TestAnswerWithoutASeenVersionIsNotRefused(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	out, err := a.svc.Answer(t.Context(), a.cal, invUID, service.AnswerWrite{Answer: mail.AnswerAccepted, From: answerMe, Organizer: answerBoss})
	if err != nil || out != (service.AnswerOutcome{Reply: "sent", Recorded: true}) {
		t.Fatalf("answer = %+v, %v; want it sent and recorded", out, err)
	}
}

// isLookup reports whether req reads the organizer's keys.
func isLookup(req *http.Request) bool {
	return req.Method == http.MethodGet && req.URL.Path == "/core/v4/keys"
}

// A slow lookup of the organizer's keys holds neither the calendar's sync
// nor its writes.
func TestAnswerLookupLeavesTheCalendarFree(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	looking, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) {
			once.Do(func() { close(looking); <-release })
		}
		return nil, nil
	})
	var rec *httptest.ResponseRecorder
	var wg sync.WaitGroup
	wg.Go(func() { rec = a.putDAV(t, body) })
	await(t, looking, "the lookup")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	unlock, err := a.svc.LockCalendar(ctx, a.cal)
	if err != nil {
		t.Errorf("the calendar's lock is held during the lookup: %v", err)
	} else {
		unlock()
	}
	close(release)
	wg.Wait()
	wantAnswer(t, rec, http.StatusNoContent, "")
}

// A lookup that outlasts the preparation's budget is 503, and a client that
// hangs up during it gets no email sent in its name: nothing is sent, and
// nothing is left to resume.
func TestAnswerLookupCutShortSendsNothing(t *testing.T) {
	t.Parallel()
	for _, hangsUp := range []bool{false, true} {
		t.Run(map[bool]string{false: "out of time", true: "the client hangs up"}[hangsUp], func(t *testing.T) {
			t.Parallel()
			r := newRig(t, protontest.Options{}, seedInvitation(nil))
			if !hangsUp {
				r.svc.SetPreSendBudget(2 * time.Second)
			}
			a := startAnswerRig(t, r)
			body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if !isLookup(req) {
					return nil, nil
				}
				if hangsUp {
					cancel()
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			rec := a.do(ctx, http.MethodPut, a.url(), body)
			if !hangsUp {
				wantAnswer(t, rec, http.StatusServiceUnavailable, "")
			}
			if o := a.order(); len(o) != 0 || a.f.Calls(http.MethodPost, "/mail/v4/messages") != 0 {
				t.Errorf("writes %v, want none and no draft", o)
			}
			a.wantLog(t, "")
		})
	}
}

// Proton asking for a human verification on any of the reply's calls raises
// the alert a write's does, and an answer that goes through ends it.
func TestAnswerHumanVerificationRaisesTheAlert(t *testing.T) {
	t.Parallel()
	const messages = "/mail/v4/messages"
	for _, tc := range []struct {
		name   string
		asked  func(req *http.Request) bool
		lost   bool // the send's answer is a 500: its draft is read back
		status int
		code   string
	}{
		{"on the send", isSend, false, http.StatusBadGateway, "reply-not-sent"},
		{"on the draft", func(req *http.Request) bool { return req.Method == http.MethodPost && req.URL.Path == messages }, false, http.StatusBadGateway, "reply-not-sent"},
		{"on the read of a lost send", func(req *http.Request) bool {
			return req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, messages+"/")
		}, true, http.StatusGatewayTimeout, "reply-outcome-unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil))
			body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
			a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				if tc.lost {
					return protonSays(req, http.StatusInternalServerError, 0), nil
				}
				if tc.asked(req) {
					return protonSays(req, http.StatusUnprocessableEntity, api.CodeHumanVerification), nil
				}
				return send()
			}, func(req *http.Request) (*http.Response, error) {
				if tc.asked(req) {
					return protonSays(req, http.StatusUnprocessableEntity, api.CodeHumanVerification), nil
				}
				return nil, nil
			})
			wantAnswer(t, a.putDAV(t, body), tc.status, tc.code)
			if h := a.health(t).HumanVerification; len(h) != 1 || h[0].Source != "write" {
				t.Errorf("human verification %+v, want the write's", h)
			}
			if !strings.Contains(a.logs.String(), "Proton asks for a human verification") {
				t.Errorf("the log does not say a person is needed:\n%s", a.logs)
			}
			if tc.lost {
				return // its intent stays: no other answer goes through yet
			}
			a.hook(nil, nil)
			wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
			if h := a.health(t).HumanVerification; len(h) != 0 {
				t.Errorf("human verification %+v after an answer went through, want none", h)
			}
		})
	}
}

// A change of mind while the first answer is running waits for it, then
// goes out: two replies in order, the last one recorded. It was planned on
// the auto-added row; the first answer upgraded it, so it is not upgraded
// again.
func TestAnswerChangedWhileRunningSendsBothInOrder(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil, autoAdded))
	served := a.get(t)
	one, two := a.during(t, partstat(t, served, "NEEDS-ACTION", "ACCEPTED"), partstat(t, served, "NEEDS-ACTION", "DECLINED"))
	wantAnswer(t, one, http.StatusNoContent, "")
	wantAnswer(t, two, http.StatusNoContent, "")
	sent := a.f.SentMail()
	if len(sent) != 2 || !strings.Contains(sent[0].ICS, "PARTSTAT=ACCEPTED") || !strings.Contains(sent[1].ICS, "PARTSTAT=DECLINED") {
		t.Fatalf("sent %+v, want accepted then declined", sent)
	}
	if o := a.order(); !slices.Equal(o, []string{"upgrade", "send", "attendees", "send", "attendees"}) {
		t.Errorf("writes in order %v", o)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=DECLINED:mailto:"+answerMe)
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityReplySent)
}

// A different answer waits for an unfinished one that settles in time, then
// runs: the wait ends with the settling, not with the budget.
func TestAnswerWaitsForTheUnfinishedOne(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "DECLINED")
	a.pendingIntent(t, store.StepSent)
	waiting := make(chan struct{})
	a.svc.OnAnswerWait(func() { close(waiting) })
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- a.do(t.Context(), http.MethodPut, a.url(), body) }()
	await(t, waiting, "the second answer to wait")
	if err := a.svc.SettleAnswer(t.Context(), "earlier"); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-done:
		wantAnswer(t, rec, http.StatusNoContent, "")
	case <-time.After(waitLimit):
		t.Fatal("the answer still waits although the earlier one settled")
	}
	if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{2}) {
		t.Errorf("%d emails, statuses %v; want one, declined", len(a.f.SentMail()), a.statuses())
	}
}

// A client that hangs up while the reply is being sent loses nothing: the
// email left once, and its status is recorded all the same.
func TestAnswerClientHangsUp(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before the send reaches Proton", "once it left", "during the status write"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				if when == "before the send reaches Proton" {
					cancel()
				}
				res, err := send()
				if when == "once it left" {
					cancel()
				}
				return res, err
			}, func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, "/attendees/") {
					cancel()
				}
				return nil, nil
			})
			a.do(ctx, http.MethodPut, a.url(), partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"))
			if len(a.f.SentMail()) != 1 || !slices.Equal(a.statuses(), []int{3}) {
				t.Errorf("%d emails, statuses %v; want one, accepted", len(a.f.SentMail()), a.statuses())
			}
			a.wantLog(t, "", store.ActivityReplySent)
			contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
		})
	}
}

// A client that hung up before its answer began gets no email sent in its
// name.
func TestAnswerClientGoneBeforeItsTurn(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	release, err := a.svc.HoldAnswers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refreshed := make(chan struct{})
	var once sync.Once
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if a.isReadBack(req) {
			once.Do(func() { close(refreshed) })
		}
		return nil, nil
	})
	done := make(chan struct{})
	go func() { defer close(done); a.do(ctx, http.MethodPut, a.url(), body) }()
	await(t, refreshed, "the PUT's refresh")
	cancel()
	await(t, done, "the PUT to end")
	release()
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
	a.wantLog(t, "")
}

// Ruling S4: on a compatibility URL the account's PARTSTAT is ignored, as in
// phase 1: 204, nothing sent.
func TestAnswerOnCompatURLIgnored(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	compat := "/dav/" + strings.TrimPrefix(a.url(), service.AccountPath(answerID))
	wantAnswer(t, a.do(t.Context(), http.MethodPut, compat, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails, want none", n)
	}
	a.wantNothingRecorded(t)
	a.wantLog(t, "")
	contains(t, "the next GET", a.get(t), "PARTSTAT=NEEDS-ACTION:mailto:"+answerMe)
}

// SCHEDULE-AGENT=CLIENT on the account's line: the status is recorded, no
// email, no draft, no lookup of the organizer's keys.
func TestAnswerNoReplyRecordsOnly(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil, autoAdded))
	body := edit(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED"), "PARTSTAT=ACCEPTED:mailto:"+answerMe, "SCHEDULE-AGENT=CLIENT;PARTSTAT=ACCEPTED:mailto:"+answerMe)
	mails := func() int { return a.f.Calls("", "/mail/") + a.f.Calls(http.MethodGet, "/core/v4/keys") }
	before := mails() // the sign-in's own
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if o := a.order(); !slices.Equal(o, []string{"upgrade", "attendees"}) {
		t.Errorf("writes in order %v, want the upgrade and the status", o)
	}
	if n := mails() - before; n != 0 {
		t.Errorf("%d mail calls, want none", n)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
	a.wantLog(t, "")
}

// series is a weekly invitation with one occurrence the organizer moved,
// which the account had accepted apart.
func series(master, exception *string) func(*protontest.Fake, string) {
	return func(f *protontest.Fake, cal string) {
		m := invitation()
		m.RRule = "FREQ=WEEKLY;COUNT=4"
		m.Card = strings.Replace(m.Card, "SEQUENCE:1", "SEQUENCE:1\r\nRRULE:FREQ=WEEKLY;COUNT=4", 1)
		*master = f.AddEvent(cal, m)
		rid := base + 7*day
		x := invitation()
		x.Start, x.End, x.RecurrenceID = rid+7200, rid+10800, &rid
		x.Card = card(invUID, "Board review", rid+7200, "SEQUENCE:1", "RECURRENCE-ID:"+stamp(rid), "ORGANIZER;CN=Boss:mailto:"+answerBoss,
			bossAttendee, meAttendee("ACCEPTED"))
		*exception = f.AddEvent(cal, x)
	}
}

// Answering a series sends one reply, records the master's status, then
// resets the account's status on the occurrences the organizer moved.
//
// What a client gets when it then PUTs the very same body again depends on
// the occurrence: its ACCEPTED was reset to NEEDS-ACTION, so the repeat now
// answers that one occurrence. Under the ETag it answered on, the repeat is
// a 412; without If-Match, it is refused pcb:invitation-occurrence. Neither
// sends an email nor writes a status.
func TestAnswerSeriesResetsExceptionRows(t *testing.T) {
	t.Parallel()
	var master, exception string
	a := newAnswerRig(t, series(&master, &exception))
	before := a.object(t, invUID)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	if n := strings.Count(string(body), "PARTSTAT=ACCEPTED:mailto:"+answerMe); n != 2 {
		t.Fatalf("precondition: %d accepted lines of the account, want the series' and the occurrence's", n)
	}
	wantAnswer(t, a.putDAV(t, body, "If-Match", before.ETag), http.StatusNoContent, "")
	calls := a.f.AttendeeCalls()
	if len(calls) != 2 || calls[0].EventID != master || calls[0].Status != 3 || calls[1].EventID != exception || calls[1].Status != 0 {
		t.Fatalf("attendee calls %+v, want the series accepted, then the occurrence reset", calls)
	}
	if len(a.f.SentMail()) != 1 {
		t.Errorf("%d emails, want 1", len(a.f.SentMail()))
	}
	a.wantLog(t, "", store.ActivityReplySent)
	after := a.get(t)
	contains(t, "the next GET", after, "PARTSTAT=ACCEPTED:mailto:"+answerMe, "PARTSTAT=NEEDS-ACTION:mailto:"+answerMe)

	wantAnswer(t, a.putDAV(t, body, "If-Match", before.ETag), http.StatusPreconditionFailed, "")
	wantAnswer(t, a.putDAV(t, body, "If-Match", a.object(t, invUID).ETag), http.StatusForbidden, "invitation-occurrence")
	wantAnswer(t, a.putDAV(t, body), http.StatusForbidden, "invitation-occurrence")
	wantAnswer(t, a.putDAV(t, after), http.StatusNoContent, "") // what the client reads back changes nothing
	if len(a.f.SentMail()) != 1 || len(a.f.AttendeeCalls()) != 2 {
		t.Errorf("%d emails and %d attendee calls after the repeats, want no more", len(a.f.SentMail()), len(a.f.AttendeeCalls()))
	}
}

// An occurrence whose reset fails keeps the whole answer pending.
func TestAnswerResetFailsStaysPending(t *testing.T) {
	t.Parallel()
	var master, exception string
	a := newAnswerRig(t, series(&master, &exception))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/attendees/") && strings.Contains(req.URL.Path, strings.TrimRight(exception, "=")) {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		}
		return nil, nil
	})
	wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
	in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
	if len(in.Exceptions) != 1 || in.Exceptions[0].EventID != exception || in.Exceptions[0].AttendeeID == "" {
		t.Errorf("exceptions %+v, want the occurrence's", in.Exceptions)
	}
}

// The answers' log cannot be written: nothing is sent.
func TestAnswerLogUnwritableSendsNothing(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	if err := os.WriteFile(a.answers().Path, []byte("not a sealed store"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := a.putDAV(t, body)
	wantAnswer(t, rec, http.StatusServiceUnavailable, "")
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
}

// The waits between the tries of an unfinished answer (design §6.4).
func TestAnswerBackoff(t *testing.T) {
	t.Parallel()
	want := []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := service.AnswerBackoff(i); got != w {
			t.Errorf("after %d failed tries %v, want %v", i, got, w)
		}
	}
}

// The service says what CalDAV answers: the code, the status and the wait.
func TestAnswerRefusalCarriesItsStatus(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.svc.AnswersSent(20, a.clk.Now())
	_, err := a.svc.PutObject(service.WithAccountURL(t.Context()), a.cal, invUID+".ics",
		partstat(t, a.object(t, invUID).Data, "NEEDS-ACTION", "ACCEPTED"), service.Precondition{})
	var wr *service.WriteRefusal
	if !errors.As(err, &wr) || wr.Code != service.RefuseTooManyAnswers || wr.Status != http.StatusTooManyRequests || wr.RetryAfter != time.Hour {
		t.Fatalf("error %v (%+v), want %s", err, wr, service.RefuseTooManyAnswers)
	}
}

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
	for _, row := range a.proton(t, invUID) {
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
			if row.ID == id && at.Token == "tokme" {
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
	var (
		mu   sync.Mutex
		dead bool
		left []byte
	)
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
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
// there: at most one email in all, never one for a draft that reads sent.
func TestRestartResumesEachStep(t *testing.T) {
	t.Parallel()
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
		{"prepared", isUpgrade, false, store.StepPrepared, 1, 3, []string{"upgrade", "send", "attendees"}, "", resumed},
		{"prepared, the upgrade applied", isUpgrade, true, store.StepPrepared, 1, 3, []string{"send", "attendees"}, "", resumed},
		{"upgraded", isNewDraft, false, store.StepUpgraded, 1, 3, []string{"send", "attendees"}, "", resumed},
		{"upgraded, a draft made", isNewDraft, true, store.StepUpgraded, 1, 3, []string{"send", "attendees"}, "", resumed},
		{"drafted", isUpload, false, store.StepDrafted, 1, 3, []string{"send", "attendees"}, "", resumed},
		{"drafted, its ICS uploaded", isUpload, true, store.StepDrafted, 1, 3, []string{"send", "attendees"}, "", resumed},
		{"sending, sent", isSend, true, store.StepSending, 1, 3, []string{"attendees"}, "", resumed},
		{"sending, not sent", isSend, false, store.StepSending, 0, 0, nil, store.StepSending, nil},
		{"sent", isStatus, false, store.StepSent, 1, 3, []string{"attendees"}, "", resumed},
		{"sent, the status applied", isStatus, true, store.StepSent, 1, 3, nil, "", resumed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id, autoAdded))
			in := a.killedAt(t, tc.reached, tc.at)
			if in.Step != tc.step {
				t.Fatalf("precondition: killed at %s, want %s", in.Step, tc.step)
			}
			a.restart(t)
			wait := a.idle(t)
			sent := a.f.SentMail()
			if len(sent) != tc.emails {
				t.Fatalf("%d emails, want %d", len(sent), tc.emails)
			}
			if in.DraftID != "" && len(sent) == 1 && sent[0].DraftID != in.DraftID {
				t.Error("the email left from another draft than the one recorded")
			}
			if o := a.order(); !slices.Equal(o, tc.writes) {
				t.Errorf("writes after the restart %v, want %v", o, tc.writes)
			}
			if st := a.status(t, id); st != tc.status {
				t.Errorf("status %d, want %d", st, tc.status)
			}
			got := a.wantLog(t, tc.left, tc.log...)
			if tc.left == "" {
				if wait != 0 {
					t.Errorf("the worker waits %v, want nothing left", wait)
				}
				contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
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
}

func newAnswerHub(t *testing.T) *answerHub {
	t.Helper()
	a := &answerHub{hubEnv: newHubEnv(t), tr: &transport{}}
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
	a.h.AlsoOnOpen(func(l *service.Local) {
		l.SetAnswerTimer(func(time.Duration) <-chan time.Time { return nil })
	})
	a.h.SkipSRP(func(username string) (api.Tokens, string) { return a.f.Login(t, username), a.f.UserID(username) })
	a.h.AlsoOnOpen(func(l *service.Local) {
		l.SetAnswerTimer(func(time.Duration) <-chan time.Time { return nil })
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
	log, err := store.NewAnswers(store.AccountDir(a.dirs.State, a.id), &seal.KeyFile{Path: a.cfg.Secrets.KeyFile}).Load()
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
