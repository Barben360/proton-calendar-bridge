package service_test

// Answers to invitations end to end: a PUT over CalDAV on the account's own
// URL, its answers switch on, through the service to the fake Proton. Every
// outcome is read where a person would see it: the HTTP answer, the email
// that left, the attendee's status at Proton, the next GET, and
// answers.sealed (the intents and the activity).

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	guest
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
	// inviteWaits and inviteTick are the same of the worker of the unfinished
	// saves of meetings, which runs only once inviteLoop is set, from the next
	// Serve on: a test that does not takes up the runs itself (ResumeInvite).
	inviteLoop  bool
	inviteWaits chan time.Duration
	inviteTick  chan time.Time
}

// guest is the account on the rig's invitation, the event uid: its attendee's
// token at Proton, and its ATTENDEE as served from its PARTSTAT on.
type guest struct {
	uid, token string
	line       func(partstat string) string
}

func newAnswerRig(t *testing.T, seed func(f *protontest.Fake, cal string)) *answerRig {
	t.Helper()
	return startAnswerRig(t, newRig(t, protontest.Options{}, seed))
}

func startAnswerRig(t *testing.T, r *rig) *answerRig {
	t.Helper()
	a := &answerRig{rig: r, guest: guest{invUID, "tokme", func(partstat string) string { return "PARTSTAT=" + partstat + ":mailto:" + answerMe }}}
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
	inviteWaits, inviteTick := make(chan time.Duration, 256), make(chan time.Time)
	a.inviteWaits, a.inviteTick = inviteWaits, inviteTick
	a.svc.HoldInviteLoop(!a.inviteLoop)
	a.svc.SetInviteTimer(func(d time.Duration) <-chan time.Time {
		inviteWaits <- d
		return inviteTick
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
	case a.isSync(req):
		name = "sync"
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

// unreadable is a 200 answer of Proton's whose body pcb cannot decode: a
// failure pcb has no words for, unlike a network or a Proton error.
func unreadable(req *http.Request) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Status: "OK", Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"Code":1000,"Keys":"not a list"}`))}
}

// url is the invitation's, on the account's own URLs.
func (a *answerRig) url() string { return caldavURL("", answerID, a.cal, service.ObjectName(a.uid)) }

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

// accepted is the invitation as served, the account's answer made ACCEPTED.
func (a *answerRig) accepted(t *testing.T) []byte {
	t.Helper()
	return edit(t, a.get(t), a.line("NEEDS-ACTION"), a.line("ACCEPTED"))
}

// pendingIntent is an unfinished "accepted" to the invitation, at step. row
// is the invitation's; none, and any try to finish it finds it over.
func (a *answerRig) pendingIntent(t *testing.T, step store.AnswerStep, row ...string) {
	t.Helper()
	in := store.AnswerIntent{ID: "earlier", CalendarID: a.cal, EventID: strings.Join(append(row, ""), ""), UID: invUID, Answer: "accepted", Sequence: 1,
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

// An organizer whose Proton address has no key gets no reply: 502, nothing is
// recorded, and the activity sends to the log. Such a guest is skipped or
// refused by a meeting's save; an answer has nobody else to tell.
func TestAnswerToAnOrganizerWithoutAKey(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")
	a.hook(nil, keyless(answerBoss))
	wantAnswer(t, a.putDAV(t, body), http.StatusBadGateway, "reply-not-sent")
	a.wantNothingRecorded(t)
	if o, n := a.order(), len(a.f.SentMail()); len(o) != 0 || n != 0 {
		t.Errorf("writes %v, %d emails; want none", o, n)
	}
	a.wantLog(t, "", store.ActivityReplyNotSent)
	if got := a.answerLog(t).Activity[0].Detail; got != "pcb could not complete it: see its log" {
		t.Errorf("the activity says %q", got)
	}
	contains(t, "the log", []byte(a.logs.String()), "a Proton address without an active key")
	a.hook(nil, nil)
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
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

// Alarms that Proton could not take after the answer was recorded are kept
// for a later try, the answer's own success told to the client.
func TestAnswerAlarmsFailStaysPending(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/personal") {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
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
// none. It is never told "done" on the first one's account: that one, over
// here, is ended at once, and this one sends its own email.
func TestAnswerEqualPartstatIsNotEnough(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*store.AnswerIntent){
		"an older version of the event": func(in *store.AnswerIntent) { in.Sequence = 0 },
		"another address":               func(in *store.AnswerIntent) { in.From = "other@proton.local" },
		"recorded without an email":     func(in *store.AnswerIntent) { in.NoReply = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil))
			a.pendingIntent(t, store.StepSent)
			if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { change(&log.Intents[0]); return nil }); err != nil {
				t.Fatal(err)
			}
			wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
			if n := len(a.f.SentMail()); n != 1 || !slices.Equal(a.statuses(), []int{3}) {
				t.Errorf("%d emails, statuses %v; want this answer's own", n, a.statuses())
			}
			a.wantLog(t, "", store.ActivityAnswerDropped, store.ActivityReplySent)
		})
	}
}

// A different answer while the first is unfinished, and cannot be finished
// yet, waits for the pre-send budget, then 503 with the wait until the
// first's next try, which the PUT's own try does not move; nothing is sent.
func TestAnswerDifferentInFlight503(t *testing.T) {
	t.Parallel()
	var id string
	r := newRig(t, protontest.Options{}, seedInvitation(&id))
	r.svc.SetPreSendBudget(time.Second)
	a := startAnswerRig(t, r)
	a.pendingIntent(t, store.StepSending, id)
	a.hook(nil, failing(http.StatusForbidden, isDraftRead))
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
	if in := a.wantLog(t, store.StepSending); in.Attempts != 0 {
		t.Errorf("%d attempts, want the worker's alone counted", in.Attempts)
	}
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
// runs: the wait ends with the settling, not with the budget. The try of the
// earlier one that the answer asks for fails first.
func TestAnswerWaitsForTheUnfinishedOne(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	body := partstat(t, a.get(t), "NEEDS-ACTION", "DECLINED")
	if d := a.idle(t); d != 0 { // Serve's first pass, before the intent exists
		t.Fatalf("precondition: the worker waits %v at start, want nothing to do", d)
	}
	a.pendingIntent(t, store.StepSent, id)
	a.hook(nil, failing(http.StatusServiceUnavailable, isStatus))
	waiting := make(chan struct{})
	a.svc.OnAnswerWait(func() { close(waiting) })
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- a.do(t.Context(), http.MethodPut, a.url(), body) }()
	await(t, waiting, "the second answer to wait")
	// Only the answer woke the worker: its next rest follows the asked try.
	a.idle(t)
	if s := a.statuses(); len(s) != 0 {
		t.Fatalf("precondition: statuses %v after the asked try, want it failed", s)
	}
	a.hook(nil, nil)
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

// ---- an agent's answer (Agenda.RespondInvitation, design §6.5) ----

func (a *answerRig) ref() service.EventRef { return service.EventRef{CalendarID: a.cal, UID: invUID} }

func (a *answerRig) respond(t *testing.T, answer service.InvitationAnswer, comment string) (service.RespondResult, error) {
	t.Helper()
	return a.svc.RespondInvitation(t.Context(), a.ref(), answer, "", comment)
}

// respondRefused asserts err is the refusal code, with reason when not "".
func respondRefused(t *testing.T, err error, code, reason string) {
	t.Helper()
	var wr *service.WriteRefusal
	if !errors.As(err, &wr) || wr.Code != code || (reason != "" && wr.Reason != reason) {
		t.Fatalf("error %v (%+v), want %s %q", err, wr, code, reason)
	}
	// The hint is the agent's next step: an answer pcb refuses was not
	// sent, and the Proton web app would refuse it too (live, E21 16.2.4:
	// "make it in the Proton web app" misled on the account's own event).
	var ee *exitcode.Error
	if !errors.As(err, &ee) || ee.Hint != service.AnswerRefusedHint {
		t.Errorf("hint of %v = %+v, want %q", err, ee, service.AnswerRefusedHint)
	}
}

// An agent's accept: the preview names what the person is asked about and
// writes nothing; then one REPLY leaves from the invited address, the
// account's status is accepted, and the master row's alarms go back to the
// calendar's defaults, in that order.
func TestRespondSendsAndRecords(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	p, err := a.svc.PreviewRespond(t.Context(), a.ref(), service.AnswerAccepted)
	if err != nil || p.From != answerMe || p.Organizer != answerBoss || p.Title != "Board review" || p.ETag != a.object(t, invUID).ETag {
		t.Fatalf("preview = %+v, %v; want the invited address, the organizer, the title and the ETag", p, err)
	}
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Fatalf("the preview wrote %v", o)
	}
	res, err := a.respond(t, service.AnswerAccepted, "")
	if err != nil || res != (service.RespondResult{Reply: "sent", Answer: "accepted"}) {
		t.Fatalf("respond = %+v, %v; want sent and accepted", res, err)
	}
	sent := a.f.SentMail()
	if len(sent) != 1 || sent[0].From != answerMe || !slices.Equal(sent[0].To, []string{answerBoss}) {
		t.Fatalf("sent %+v, want one reply from the account to the organizer", sent)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "METHOD:REPLY\r\n", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+answerMe+"\r\n")
	lacks(t, "the reply", []byte(sent[0].ICS), "COMMENT")
	if calls := a.f.AttendeeCalls(); len(calls) != 1 || calls[0].EventID != id || calls[0].Status != events.StatusAccepted {
		t.Errorf("attendee calls %+v, want the account's accepted", calls)
	}
	if o := a.order(); !slices.Equal(o, []string{"send", "attendees", "personal"}) {
		t.Errorf("writes in order %v, want the reply, the status, the alarms", o)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
	a.wantLog(t, "", store.ActivityReplySent)

	// The same answer again sends nothing and touches no alarm.
	res, err = a.respond(t, service.AnswerAccepted, "")
	if err != nil || res.Reply != "none" {
		t.Errorf("the same answer again = %+v, %v; want reply none", res, err)
	}
	if len(a.f.SentMail()) != 1 || len(a.f.PersonalCalls()) != 1 || len(a.f.AttendeeCalls()) != 1 {
		t.Errorf("%d emails, %d personal and %d attendee calls after the same answer, want 1 each",
			len(a.f.SentMail()), len(a.f.PersonalCalls()), len(a.f.AttendeeCalls()))
	}
}

// Proton's rule on the master row: the calendar's default alarms (null) on
// accepted or tentative, none ([]) on declined, the row's colour re-sent.
// An alarms write that fails keeps null in the intent, and the later try
// writes null again.
func TestRespondAlarmsRule(t *testing.T) {
	t.Parallel()
	for answer, want := range map[service.InvitationAnswer]string{
		service.AnswerAccepted: "null", service.AnswerTentative: "null", service.AnswerDeclined: "[]",
	} {
		t.Run(string(answer), func(t *testing.T) {
			t.Parallel()
			var id string
			a := newAnswerRig(t, seedInvitation(&id))
			if _, err := a.respond(t, answer, ""); err != nil {
				t.Fatal(err)
			}
			c := a.f.PersonalCalls()
			if len(c) != 1 || c[0].EventID != id || string(c[0].Body["Notifications"]) != want || string(c[0].Body["Color"]) != `"`+green+`"` {
				t.Fatalf("personal calls %+v, want the master's Notifications %s with its colour", c, want)
			}
			if answer == service.AnswerDeclined {
				lacks(t, "the next GET", a.get(t), "BEGIN:VALARM")
			}
		})
	}

	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/personal") {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		}
		return nil, nil
	})
	res, err := a.respond(t, service.AnswerAccepted, "")
	if err != nil || res.Reply != "recorded-later" {
		t.Fatalf("respond = %+v, %v; want recorded-later", res, err)
	}
	in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending)
	if len(in.Alarms) != 1 || in.Alarms[0].EventID != id || string(in.Alarms[0].Notifications) != "null" {
		t.Fatalf("intent alarms %+v, want the master's null", in.Alarms)
	}
	a.untilIdle(t, 30*time.Second)
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("the worker waits %v more, want nothing left", d)
	}
	// The first write never reached the fake (the hook answered it).
	c := a.f.PersonalCalls()
	if len(c) != 1 || string(c[0].Body["Notifications"]) != "null" {
		t.Errorf("personal calls %+v, want the later try to write null", c)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
}

// The comment goes in the REPLY's COMMENT only: the attendees PUT carries
// Status and UpdateTime alone.
func TestRespondCommentInReply(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	var bodies []string
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/attendees/") {
			b, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(b))
			bodies = append(bodies, string(b))
		}
		return nil, nil
	})
	if _, err := a.respond(t, service.AnswerTentative, "Running late, see you there"); err != nil {
		t.Fatal(err)
	}
	sent := a.f.SentMail()
	if len(sent) != 1 {
		t.Fatalf("sent %+v, want one reply", sent)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "COMMENT:Running late\\, see you there\r\n")
	if len(bodies) != 1 || strings.Contains(bodies[0], "Comment") || !strings.Contains(bodies[0], `"Status":`+strconv.Itoa(events.StatusTentative)+",") {
		t.Errorf("attendee bodies %q, want one with the status and no Comment", bodies)
	}
}

// The account's own event is no invitation: refused before any call.
func TestRespondNotInvitationRefused(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddEvent(cal, protontest.Event{UID: invUID, Start: base, End: base + 3600, Color: green, Card: card(invUID, "Mine", base)})
	})
	_, err := a.svc.PreviewRespond(t.Context(), a.ref(), service.AnswerAccepted)
	respondRefused(t, err, service.RefuseInvitation, "the event is not an invitation")
	_, err = a.respond(t, service.AnswerAccepted, "")
	respondRefused(t, err, service.RefuseInvitation, "the event is not an invitation")
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Errorf("writes %v, want none", o)
	}
}

// One occurrence cannot be answered: refused before any call.
func TestRespondOccurrenceRefused(t *testing.T) {
	t.Parallel()
	var master, exception string
	a := newAnswerRig(t, series(&master, &exception))
	ref := a.ref()
	ref.RecurrenceID = &service.EventTime{At: time.Unix(base+7*day, 0).UTC()}
	_, err := a.svc.PreviewRespond(t.Context(), ref, service.AnswerAccepted)
	respondRefused(t, err, service.RefuseInvitationOccurrence, "")
	_, err = a.svc.RespondInvitation(t.Context(), ref, service.AnswerAccepted, "", "")
	respondRefused(t, err, service.RefuseInvitationOccurrence, "")
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Errorf("writes %v, want none", o)
	}
}

// The account invited on an alias answers from the alias, never from its
// primary address. An invited address pcb cannot sign for is refused.
func TestRespondFromTheInvitedAddress(t *testing.T) {
	t.Parallel()
	const alias = "alias@proton.local"
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddAddress(f.Username, alias)
		e := invitation()
		e.Card = strings.ReplaceAll(e.Card, answerMe, alias)
		f.AddEvent(cal, e)
	})
	if p, err := a.svc.PreviewRespond(t.Context(), a.ref(), service.AnswerDeclined); err != nil || p.From != alias {
		t.Fatalf("preview = %+v, %v; want from %s", p, err, alias)
	}
	if _, err := a.respond(t, service.AnswerDeclined, ""); err != nil {
		t.Fatal(err)
	}
	if sent := a.f.SentMail(); len(sent) != 1 || sent[0].From != alias {
		t.Fatalf("sent %+v, want one reply from %s", sent, alias)
	}

	const locked = "locked@proton.local"
	k := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddKeylessAddress(f.Username, locked)
		e := invitation()
		e.Card = strings.ReplaceAll(e.Card, answerMe, locked)
		f.AddEvent(cal, e)
	})
	_, err := k.respond(t, service.AnswerAccepted, "")
	respondRefused(t, err, service.RefuseInvitation, "pcb cannot send from the invited address: its key is not unlocked")
	if o := k.order(); len(o) != 0 || len(k.f.SentMail()) != 0 {
		t.Errorf("writes %v, want none", o)
	}
}

// The answers switch off: refused, nothing sent.
func TestRespondSwitchOffRefused(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
		t.Fatal(err)
	}
	_, err := a.respond(t, service.AnswerAccepted, "")
	if err == nil || !strings.Contains(err.Error(), "answering invitations is off for this account") {
		t.Fatalf("respond with the switch off = %v", err)
	}
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Errorf("writes %v, want none", o)
	}
}

// The answer's failures are the CalDAV path's: a send Proton refuses, a
// send that stalls and cannot be read back, the 21st reply of the hour.
func TestRespondErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		setup  func(a *answerRig)
		code   string
		status int
		wait   time.Duration
	}{
		{"refused send", func(a *answerRig) {
			a.hook(func(req *http.Request, _ func() (*http.Response, error)) (*http.Response, error) {
				return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
			}, nil)
		}, service.RefuseReplyNotSent, http.StatusBadGateway, 0},
		{"stalled send", func(a *answerRig) {
			a.hook(func(*http.Request, func() (*http.Response, error)) (*http.Response, error) { return nil, errReset },
				func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/mail/v4/messages/") {
						return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
					}
					return nil, nil
				})
		}, service.RefuseReplyOutcomeUnknown, http.StatusGatewayTimeout, 0},
		{"21st answer", func(a *answerRig) { a.svc.AnswersSent(20, a.clk.Now()) }, service.RefuseTooManyAnswers, http.StatusTooManyRequests, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, seedInvitation(nil))
			tc.setup(a)
			_, err := a.respond(t, service.AnswerAccepted, "")
			var wr *service.WriteRefusal
			if !errors.As(err, &wr) || wr.Code != tc.code || wr.Status != tc.status || wr.RetryAfter != tc.wait {
				t.Fatalf("error %v (%+v), want %s %d after %v", err, wr, tc.code, tc.status, tc.wait)
			}
			a.wantNothingRecorded(t)
		})
	}
}

// The person was asked about one version of the invitation: once pcb holds
// another (here a new title, which the meeting check alone lets through),
// the answer on the ETag they saw is refused and nothing is sent; on the
// current ETag it goes.
func TestRespondOnTheVersionAsked(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	p, err := a.svc.PreviewRespond(t.Context(), a.ref(), service.AnswerAccepted)
	if err != nil {
		t.Fatal(err)
	}
	e := invitation()
	e.Card = card(invUID, "Board review, room 4", base, "SEQUENCE:1", "ORGANIZER;CN=Boss:mailto:"+answerBoss, bossAttendee, meAttendee("NEEDS-ACTION"))
	a.f.UpdateEvent(a.cal, id, e)
	a.s.next(t, false) // a sync pass: pcb holds the new version
	now := a.object(t, invUID).ETag
	if now == p.ETag {
		t.Fatal("precondition: the ETag did not change")
	}
	_, err = a.svc.RespondInvitation(t.Context(), a.ref(), service.AnswerAccepted, p.ETag, "")
	wantIs(t, err, service.ErrPreconditionFailed)
	if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
		t.Fatalf("writes %v, want none", o)
	}
	if res, err := a.svc.RespondInvitation(t.Context(), a.ref(), service.AnswerAccepted, now, ""); err != nil || res.Reply != service.ReplySent {
		t.Errorf("on the current ETag = %+v, %v; want sent", res, err)
	}
}

// While the invites switch is on, an agent, whose calls are on no account
// URL, answers under the ETag it read: the compatibility URLs', not the one
// the account's own URLs serve.
func TestRespondOnTheETagReadWithInvitesOn(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(nil))
	setInvites(t, a.env, true, true)
	d, err := a.svc.Event(t.Context(), a.ref())
	if err != nil {
		t.Fatal(err)
	}
	own, err := a.svc.Event(service.WithAccountURL(t.Context()), a.ref())
	if err != nil || own.ETag == d.ETag {
		t.Fatalf("precondition: the account's own URLs serve ETag %s (%v), want another than %s", own.ETag, err, d.ETag)
	}
	if res, err := a.svc.RespondInvitation(t.Context(), a.ref(), service.AnswerAccepted, d.ETag, ""); err != nil || res.Reply != service.ReplySent {
		t.Errorf("on the ETag read = %+v, %v; want sent", res, err)
	}
}

// Proton's alarms rule follows the status Proton holds, read when the
// answer runs, not the cache's: a new answer there gets the rule even when
// the cache already showed it; one Proton already holds gets nothing.
func TestRespondAlarmsFollowProton(t *testing.T) {
	t.Parallel()
	behind := func(t *testing.T, cached, proton string) (*answerRig, string) {
		t.Helper()
		var id string
		a := newAnswerRig(t, seedInvitation(&id, func(e *protontest.Event) {
			e.Card = card(invUID, "Board review", base, "SEQUENCE:1", "ORGANIZER;CN=Boss:mailto:"+answerBoss, bossAttendee, meAttendee(cached))
		}))
		a.get(t) // the cache holds cached
		e := invitation()
		e.Card = card(invUID, "Board review", base, "SEQUENCE:1", "ORGANIZER;CN=Boss:mailto:"+answerBoss, bossAttendee, meAttendee(proton))
		a.f.UpdateEvent(a.cal, id, e) // Proton holds proton; the cache does not know yet (the rig's sync passes wait)
		return a, id
	}
	t.Run("the cache already accepted, Proton declined", func(t *testing.T) {
		t.Parallel()
		a, id := behind(t, "ACCEPTED", "DECLINED")
		res, err := a.respond(t, service.AnswerAccepted, "")
		if err != nil || res.Reply != service.ReplySent {
			t.Fatalf("respond = %+v, %v; want sent", res, err)
		}
		c := a.f.PersonalCalls()
		if len(c) != 1 || c[0].EventID != id || string(c[0].Body["Notifications"]) != "null" {
			t.Errorf("personal calls %+v, want the calendar's defaults on the master", c)
		}
	})
	t.Run("the cache unanswered, Proton accepted", func(t *testing.T) {
		t.Parallel()
		a, _ := behind(t, "NEEDS-ACTION", "ACCEPTED")
		res, err := a.respond(t, service.AnswerAccepted, "")
		if err != nil || res.Reply != service.ReplyNone {
			t.Fatalf("respond = %+v, %v; want none", res, err)
		}
		if o := a.order(); len(o) != 0 || len(a.f.SentMail()) != 0 {
			t.Errorf("writes %v, want none: Proton already holds the answer", o)
		}
	})
}

// An agent's answer is still being recorded when the person saves their own
// alarms over CalDAV; the agent then repeats the same answer. The repeat
// succeeds without sending anything, and it does not put Proton's rule back
// over the person's alarms: theirs are the ones Proton keeps.
func TestRespondRepeatKeepsThePersonsAlarms(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/attendees/") {
			return protonSays(req, http.StatusServiceUnavailable, 0), nil
		}
		return nil, nil
	})
	if res, err := a.respond(t, service.AnswerAccepted, ""); err != nil || res.Reply != service.ReplyRecordedLater {
		t.Fatalf("respond = %+v, %v; want recorded-later", res, err)
	}
	a.untilIdle(t, 30*time.Second)
	// The person's own alarms, saved while the answer is unfinished.
	wantAnswer(t, a.putDAV(t, edit(t, a.get(t), "TRIGGER:-PT30M", "TRIGGER:-PT10M")), http.StatusNoContent, "")
	if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); len(in.Alarms) != 0 {
		t.Fatalf("intent alarms %+v after the person's save, want none left", in.Alarms)
	}
	res, err := a.respond(t, service.AnswerAccepted, "")
	if err != nil {
		t.Fatalf("the repeat = %v, want it to succeed", err)
	}
	if res.Answer != "accepted" || len(a.f.SentMail()) != 1 {
		t.Errorf("the repeat = %+v with %d emails, want accepted and still 1", res, len(a.f.SentMail()))
	}
	if in := a.wantLog(t, store.StepSent, store.ActivityReplySent, store.ActivityStatusPending); len(in.Alarms) != 0 {
		t.Errorf("intent alarms %+v after the repeat, want none: the person's stay", in.Alarms)
	}
	a.hook(nil, nil)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("the worker waits %v more, want nothing left", d)
	}
	a.wantLog(t, "", store.ActivityReplySent, store.ActivityStatusPending, store.ActivityStatusRecorded)
	c := a.f.PersonalCalls()
	if len(c) == 0 || string(c[len(c)-1].Body["Notifications"]) == "null" {
		t.Errorf("personal calls %+v, want the person's alarms last", c)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe, "TRIGGER:-PT10M\r\n")
}
