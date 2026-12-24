package mail_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

// seen is one request the client sent: method, path and body.
type seen struct {
	method, path string
	body         []byte
	query        url.Values
}

// tap records every request the client sends. When set, log is told
// "METHOD /path" of each, and a request named in cuts is given up once its
// channel closes, as a client's timeout would (the caller's context alive).
type tap struct {
	mu   sync.Mutex
	reqs []seen
	log  func(string)
	cuts map[string]<-chan struct{}
	// answers replaces the body of a 200 to "METHOD /path".
	answers map[string]string
}

func (tp *tap) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	tp.mu.Lock()
	tp.reqs = append(tp.reqs, seen{r.Method, r.URL.Path, body, r.URL.Query()})
	log, cut := tp.log, tp.cuts[r.Method+" "+r.URL.Path]
	answer, rewrite := tp.answers[r.Method+" "+r.URL.Path]
	tp.mu.Unlock()
	if log != nil {
		log(r.Method + " " + r.URL.Path)
	}
	if cut == nil {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err == nil && rewrite && resp.StatusCode == http.StatusOK {
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(strings.NewReader(answer))
			resp.ContentLength = int64(len(answer))
			resp.Header.Del("Content-Length")
		}
		return resp, err
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-cut:
			cancel()
		case <-ctx.Done():
		}
	}()
	resp, err := http.DefaultTransport.RoundTrip(r.WithContext(ctx))
	if err != nil && r.Context().Err() == nil {
		return nil, fmt.Errorf("tap: %w", os.ErrDeadlineExceeded)
	}
	return resp, err
}

// answerWith replaces the body of the next 200s to method and path.
func (tp *tap) answerWith(method, path, body string) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if tp.answers == nil {
		tp.answers = map[string]string{}
	}
	tp.answers[method+" "+path] = body
}

// cutWhen gives up on the next requests to method and path once ch closes.
func (tp *tap) cutWhen(method, path string, ch <-chan struct{}) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if tp.cuts == nil {
		tp.cuts = map[string]<-chan struct{}{}
	}
	tp.cuts[method+" "+path] = ch
}

// logTo makes the tap tell log of each request from now on.
func (tp *tap) logTo(log func(string)) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	tp.log = log
}

// sent returns the requests to method and path, in order.
func (tp *tap) sent(method, path string) []seen {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	var out []seen
	for _, s := range tp.reqs {
		if s.method == method && s.path == path {
			out = append(out, s)
		}
	}
	return out
}

// queries returns the query of each request to method and path, in order.
func (tp *tap) queries(method, path string) []url.Values {
	var out []url.Values
	for _, s := range tp.sent(method, path) {
		out = append(out, s.query)
	}
	return out
}

func (tp *tap) count() int {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	return len(tp.reqs)
}

const (
	pgpAddr   = "pgp-organizer@example.test"
	clearAddr = "clear-organizer@example.test"
)

// rig is a logged-in session on the fake: the member's first address and
// its key, an internal organizer (another user of the fake), an external
// one with a PGP key, and an external one without.
type rig struct {
	f        *protontest.Fake
	c        *api.Client
	tap      *tap
	from     gpa.Address
	kr       *crypto.KeyRing
	internal string
	pgpKey   *crypto.Key
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigWith(t, protontest.Options{})
}

func newRigWith(t *testing.T, o protontest.Options) *rig {
	t.Helper()
	f := protontest.New(t, o)
	tp := &tap{}
	c := api.New(f.Login(t, f.Username), api.Options{
		BaseURL: f.URL, Limiter: rate.NewLimiter(rate.Inf, 1),
		HTTP:  &http.Client{Timeout: 10 * time.Second, Transport: tp},
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	_, addrs, err := keys.Fetch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{f: f, c: c, tap: tp, kr: f.AddressKeyRing()}
	for _, a := range addrs {
		if strings.HasPrefix(a.Email, f.Username+"@") {
			r.from = a
		}
	}
	if r.from.Email == "" {
		t.Fatal("no first address")
	}
	f.AddUser("organizer", "organizer-pass-not-a-secret")
	r.internal = "organizer@" + strings.SplitN(r.from.Email, "@", 2)[1]
	if r.pgpKey, err = crypto.GenerateKey("Organizer", pgpAddr, "x25519", 0); err != nil {
		t.Fatal(err)
	}
	f.SetRecipientKey(pgpAddr, r.pgpKey)
	return r
}

// reply is the REPLY of the member to an event organised by to.
func (r *rig) reply(t *testing.T, to string) mail.Message {
	t.Helper()
	ev := vevent(t, "UID:rsvp-1@x", "DTSTART:20261215T090000Z", "DTEND:20261215T100000Z",
		"SUMMARY:Kick-off", "ORGANIZER:mailto:"+to, "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:"+r.from.Email)
	m, err := mail.BuildReply(mail.Reply{From: r.from.Email, To: to, Answer: mail.AnswerAccepted, Event: ev, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// draft creates the reply's draft to to and attaches its ICS.
func (r *rig) draft(t *testing.T, to string, m mail.Message) mail.Draft {
	t.Helper()
	d, err := mail.CreateDraft(t.Context(), r.c, r.from, r.kr, plain(to), m)
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if err := mail.AttachICS(t.Context(), r.c, r.kr, &d, m); err != nil {
		t.Fatalf("AttachICS: %v", err)
	}
	return d
}

func (r *rig) lookup(t *testing.T, to string) mail.Recipient {
	t.Helper()
	rcp, err := mail.LookupRecipient(t.Context(), r.c, to)
	if err != nil {
		t.Fatalf("LookupRecipient(%s): %v", to, err)
	}
	return rcp
}

// to is the addressee of email, its keys looked up.
func (r *rig) to(t *testing.T, email string) []mail.Addressee {
	t.Helper()
	return one(email, r.lookup(t, email))
}

// one is a list of the one addressee email sealed for rcp.
func one(email string, rcp mail.Recipient) []mail.Addressee {
	return []mail.Addressee{{Email: email, Recipient: rcp}}
}

// plain is a list of the one addressee email, for a call that does not seal.
func plain(email string) []mail.Addressee { return []mail.Addressee{{Email: email}} }

// draftMessage is the draft as Proton serves it.
func (r *rig) draftMessage(t *testing.T, id string) gpa.Message {
	t.Helper()
	var out struct{ Message gpa.Message }
	if err := r.c.Get(t.Context(), "/mail/v4/messages/"+id, nil, &out); err != nil {
		t.Fatal(err)
	}
	return out.Message
}

func TestMailAvailable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	if ok, err := mail.MailAvailable(t.Context(), r.c); !ok || err != nil {
		t.Fatalf("mail allowed: %v, %v; want true", ok, err)
	}
	r.f.DenyMail(true)
	if ok, err := mail.MailAvailable(t.Context(), r.c); ok || err != nil {
		t.Fatalf("mail denied (403/9101): %v, %v; want false and no error", ok, err)
	}
	r.f.DenyMail(false)
	for range 3 { // a GET is tried three times on a 5xx
		r.f.FailNext(http.MethodGet, "/mail/v4/settings", 500, 0, 0)
	}
	if ok, err := mail.MailAvailable(t.Context(), r.c); ok || err == nil {
		t.Fatalf("500: %v, %v; want an error", ok, err)
	}
	r.f.FailNext(http.MethodGet, "/mail/v4/settings", 403, 9100, 0)
	if ok, err := mail.MailAvailable(t.Context(), r.c); ok || err == nil {
		t.Fatalf("403 with another code: %v, %v; want an error", ok, err)
	}
	if n := r.f.Calls(http.MethodGet, "/mail/v4/settings"); n != 6 {
		t.Errorf("%d GET /mail/v4/settings, want 6", n)
	}
}

func TestRecipientLimit(t *testing.T) {
	t.Parallel()
	limit := func(r *rig, want int) {
		t.Helper()
		if n, err := mail.RecipientLimit(t.Context(), r.c); n != want || err != nil {
			t.Errorf("RecipientLimit = %d, %v; want %d", n, err, want)
		}
	}
	limit(newRigWith(t, protontest.Options{RecipientLimit: 25}), 25)
	r := newRig(t)
	limit(r, 100) // the fake's own setting
	for _, body := range []string{
		`{"Code":1000,"MailSettings":{"RecipientLimit":0}}`,
		`{"Code":1000,"MailSettings":{"RecipientLimit":-1}}`,
		`{"Code":1000,"MailSettings":{}}`,
		`{"Code":1000}`,
	} {
		r.tap.answerWith(http.MethodGet, "/mail/v4/settings", body)
		limit(r, 100)
	}
	for range 3 { // a GET is tried three times on a 5xx
		r.f.FailNext(http.MethodGet, "/mail/v4/settings", 500, 0, 0)
	}
	if n, err := mail.RecipientLimit(t.Context(), r.c); err == nil {
		t.Errorf("a 500 gave %d, want an error", n)
	}
}

func TestLookupRecipientSchemes(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	in := r.lookup(t, r.internal)
	if !in.Internal || in.Scheme != gpa.InternalScheme || in.Key == nil {
		t.Errorf("internal: %+v, want Internal with a key", in)
	}
	pgp := r.lookup(t, pgpAddr)
	if pgp.Internal || pgp.Scheme != gpa.PGPMIMEScheme || pgp.Key == nil ||
		pgp.Key.GetKeys()[0].GetFingerprint() != r.pgpKey.GetFingerprint() {
		t.Errorf("external with a key: %+v, want PGP/MIME to that key", pgp)
	}
	clr := r.lookup(t, clearAddr)
	if clr.Internal || clr.Scheme != gpa.ClearScheme || clr.Key != nil {
		t.Errorf("external without a key: %+v, want Clear and no key", clr)
	}
	if n := len(r.tap.sent(http.MethodGet, "/core/v4/keys")); n != 3 {
		t.Errorf("%d key lookups, want 3", n)
	}
}

// An address /core/v4/keys refuses is unreachable, and a lookup that failed
// for another reason is not: a save must refuse the first and only retry the
// second.
func TestLookupRecipientUnreachable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.f.SetUnreachable("gone@proton.example")
	_, err := mail.LookupRecipient(t.Context(), r.c, "gone@proton.example")
	if !errors.Is(err, mail.ErrUnreachable) {
		t.Fatalf("lookup of an unreachable address: %v, want ErrUnreachable", err)
	}
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Status != http.StatusUnprocessableEntity {
		t.Errorf("the Proton answer is not kept: %v", err)
	}
	if rcp := r.lookup(t, r.internal); !rcp.Internal {
		t.Errorf("another address: %+v, want Internal", rcp)
	}
}

// A Proton address pcb has no key to encrypt to is one it cannot send to, and
// so is any whose key does not parse: no retry gives a key.
func TestLookupRecipientWithoutAUsableKeyIsUnreachable(t *testing.T) {
	t.Parallel()
	broken := `{"Flags":3,"PublicKey":"not a key"}`
	for name, answer := range map[string]string{
		"internal, no key":               `{"Code":1000,"RecipientType":1,"Keys":[]}`,
		"internal, no active key":        `{"Code":1000,"RecipientType":1,"Keys":[{"Flags":1,"PublicKey":"not a key"}]}`,
		"internal, a key does not parse": `{"Code":1000,"RecipientType":1,"Keys":[` + broken + `]}`,
		"external, a key does not parse": `{"Code":1000,"RecipientType":2,"Keys":[` + broken + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.tap.answerWith(http.MethodGet, "/core/v4/keys", answer)
			_, err := mail.LookupRecipient(t.Context(), r.c, r.internal)
			if !errors.Is(err, mail.ErrUnreachable) {
				t.Fatalf("lookup: %v, want ErrUnreachable", err)
			}
			if strings.Contains(err.Error(), "@") {
				t.Errorf("the error names the address: %v", err)
			}
		})
	}
}

func TestLookupRecipientTransientIsNotUnreachable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		status, code int
		times        int
	}{
		{"502", 502, 0, 3},                              // a GET is tried three times on a 5xx
		{"429", 429, 2028, 3},                           // a 429 is retried too, then returned
		{"408", 408, 0, 1},                              // a timeout is not a refusal
		{"422/9001", 422, api.CodeHumanVerification, 1}, // the session must prove it is human
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			for range tc.times {
				r.f.FailNext(http.MethodGet, "/core/v4/keys", tc.status, tc.code, 0)
			}
			_, err := mail.LookupRecipient(t.Context(), r.c, r.internal)
			if err == nil || errors.Is(err, mail.ErrUnreachable) {
				t.Fatalf("%d on the keys: %v, want an error that is not ErrUnreachable", tc.status, err)
			}
		})
	}
}

// A session without the mail scope refuses every lookup: that is the
// session's, not the guest's.
func TestLookupRecipientNoMailScopeIsNotUnreachable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.f.FailNext(http.MethodGet, "/core/v4/keys", http.StatusForbidden, api.CodeInsufficientScope, 0)
	_, err := mail.LookupRecipient(t.Context(), r.c, r.internal)
	if err == nil || errors.Is(err, mail.ErrUnreachable) {
		t.Fatalf("403/9101 on the keys: %v, want an error that is not ErrUnreachable", err)
	}
}

// For each scheme the email that leaves is the REPLY: its ICS holds
// METHOD:REPLY, it goes to the organizer alone, and the draft then reads
// sent.
func TestDraftThenSendDeliversReply(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for _, tc := range []struct {
		name, to string
		scheme   gpa.EncryptionScheme
	}{
		{"internal", r.internal, gpa.InternalScheme},
		{"pgp", pgpAddr, gpa.PGPMIMEScheme},
		{"clear", clearAddr, gpa.ClearScheme},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := r.reply(t, tc.to)
			d := r.draft(t, tc.to, m)
			before := len(r.f.SentMail())
			if st, err := mail.DraftState(t.Context(), r.c, d.ID); err != nil || st != mail.StateDraft {
				t.Fatalf("before the send: %v, %v; want draft", st, err)
			}
			if err := mail.SendDraft(t.Context(), r.c, d, r.kr, r.to(t, tc.to), m); err != nil {
				t.Fatalf("SendDraft: %v", err)
			}
			sent := r.f.SentMail()
			if len(sent) != before+1 {
				t.Fatalf("%d emails left, want 1", len(sent)-before)
			}
			got := sent[len(sent)-1]
			if got.DraftID != d.ID || got.Direct || got.From != r.from.Email || len(got.To) != 1 || got.To[0] != tc.to {
				t.Errorf("email = draft %q direct %v from %q to %v; want draft %q from %q to %q",
					got.DraftID, got.Direct, got.From, got.To, d.ID, r.from.Email, tc.to)
			}
			if got.Schemes[tc.to] != int(tc.scheme) || len(got.Schemes) != 1 {
				t.Errorf("schemes = %v, want %s: %d", got.Schemes, tc.to, tc.scheme)
			}
			if !strings.Contains(got.ICS, "METHOD:REPLY") || got.ICS != string(m.ICS) {
				t.Errorf("ICS received:\n%s\nwant the REPLY:\n%s", got.ICS, m.ICS)
			}
			if got.Body != m.Body || got.Subject != m.Subject {
				t.Errorf("body %q subject %q, want %q, %q", got.Body, got.Subject, m.Body, m.Subject)
			}
			if st, err := mail.DraftState(t.Context(), r.c, d.ID); err != nil || st != mail.StateSent {
				t.Errorf("after the send: %v, %v; want sent", st, err)
			}
		})
	}
}

// The draft is one POST of a text/plain message to the organizer, without
// ParentID (design §6.4) and without attachment until AttachICS, which adds
// invite.ics as text/calendar; method=REPLY.
func TestCreateDraftPlainNoParent(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d, err := mail.CreateDraft(t.Context(), r.c, r.from, r.kr, plain(clearAddr), m)
	if err != nil {
		t.Fatal(err)
	}
	posts := r.tap.sent(http.MethodPost, "/mail/v4/messages")
	if len(posts) != 1 {
		t.Fatalf("%d draft POSTs, want 1", len(posts))
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(posts[0].body, &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ParentID", "Action"} {
		if _, ok := body[k]; ok {
			t.Errorf("the draft body has %s: %s", k, posts[0].body)
		}
	}
	var msg gpa.DraftTemplate
	if err := json.Unmarshal(body["Message"], &msg); err != nil {
		t.Fatal(err)
	}
	if msg.MIMEType != "text/plain" || msg.Subject != m.Subject || len(msg.ToList) != 1 || msg.ToList[0].Address != clearAddr ||
		msg.Sender == nil || msg.Sender.Address != r.from.Email || len(msg.CCList)+len(msg.BCCList) != 0 {
		t.Errorf("draft template = %+v", msg)
	}
	enc, err := crypto.NewPGPMessageFromArmored(msg.Body)
	if err != nil {
		t.Fatalf("the draft body is not an armored message: %v", err)
	}
	plain, err := r.kr.Decrypt(enc, nil, 0)
	if err != nil || plain.GetString() != m.Body {
		t.Errorf("the draft body decrypts to %q (%v), want the reply's body", plain.GetString(), err)
	}
	if strings.Contains(string(posts[0].body), "METHOD:REPLY") || strings.Contains(string(posts[0].body), m.Body) {
		t.Error("the draft POST carries the body or the ICS in clear")
	}
	if got := r.draftMessage(t, d.ID); len(got.Attachments) != 0 || mail.AttKey(d) != nil {
		t.Fatalf("before AttachICS: %d attachment(s), key %v; want none", len(got.Attachments), mail.AttKey(d))
	}
	if err := mail.AttachICS(t.Context(), r.c, r.kr, &d, m); err != nil {
		t.Fatal(err)
	}
	got := r.draftMessage(t, d.ID)
	if len(got.Attachments) != 1 || got.Attachments[0].Name != "invite.ics" ||
		got.Attachments[0].MIMEType != "text/calendar; method=REPLY; charset=utf-8" || got.Attachments[0].Disposition != gpa.AttachmentDisposition {
		t.Fatalf("attachments = %+v, want invite.ics as text/calendar; method=REPLY", got.Attachments)
	}
	if mail.AttKey(d) == nil {
		t.Error("AttachICS left the attachment key unset")
	}
	if strings.Contains(string(r.tap.sent(http.MethodPost, "/mail/v4/attachments")[0].body), "METHOD:REPLY") {
		t.Error("the attachment upload carries the ICS in clear")
	}
}

// After a restart LoadDraft reads the draft back with its attachment key:
// a send from it delivers the ICS. Before AttachICS it has none, and a
// clear send then refuses without sending.
func TestLoadDraftKeepsAttachmentKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d, err := mail.CreateDraft(t.Context(), r.c, r.from, r.kr, plain(clearAddr), m)
	if err != nil {
		t.Fatal(err)
	}
	early, st, err := mail.LoadDraft(t.Context(), r.c, r.kr, d.ID)
	if err != nil || st != mail.StateDraft || early.ID != d.ID || mail.AttKey(early) != nil {
		t.Fatalf("before AttachICS: %+v %v %v; want the draft, no attachment key", early, st, err)
	}
	n := r.tap.count()
	err = mail.SendDraft(t.Context(), r.c, early, r.kr, r.to(t, clearAddr), m)
	if !errors.Is(err, api.ErrNotSent) || len(r.f.SentMail()) != 0 || r.tap.count() != n+1 { // +1: the key lookup
		t.Fatalf("send without the ICS: %v, %d email(s), %d request(s); want ErrNotSent and nothing sent", err, len(r.f.SentMail()), r.tap.count()-n)
	}
	if err := mail.AttachICS(t.Context(), r.c, r.kr, &d, m); err != nil {
		t.Fatal(err)
	}
	loaded, st, err := mail.LoadDraft(t.Context(), r.c, r.kr, d.ID)
	if err != nil || st != mail.StateDraft || mail.AttKey(loaded) == nil {
		t.Fatalf("after AttachICS: %v %v, key %v", st, err, mail.AttKey(loaded))
	}
	if !bytes.Equal(mail.AttKey(loaded).Key, mail.AttKey(d).Key) {
		t.Error("the loaded attachment key is not the one attached")
	}
	if err := mail.SendDraft(t.Context(), r.c, loaded, r.kr, r.to(t, clearAddr), m); err != nil {
		t.Fatal(err)
	}
	sent := r.f.SentMail()
	if len(sent) != 1 || sent[0].ICS != string(m.ICS) {
		t.Fatalf("sent = %+v, want the ICS delivered", sent)
	}
	if _, st, err := mail.LoadDraft(t.Context(), r.c, r.kr, d.ID); err != nil || st != mail.StateSent {
		t.Errorf("LoadDraft after the send: %v, %v; want sent", st, err)
	}
}

func TestDraftStateDraftAndGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	d := r.draft(t, clearAddr, m)
	if st, err := mail.DraftState(t.Context(), r.c, d.ID); err != nil || st != mail.StateDraft {
		t.Fatalf("new draft: %v, %v", st, err)
	}
	if err := mail.DeleteDraft(t.Context(), r.c, d.ID); err != nil {
		t.Fatal(err)
	}
	if st, err := mail.DraftState(t.Context(), r.c, d.ID); err != nil || st != mail.StateGone {
		t.Errorf("deleted draft: %v, %v; want gone", st, err)
	}
	if _, st, err := mail.LoadDraft(t.Context(), r.c, r.kr, d.ID); err != nil || st != mail.StateGone {
		t.Errorf("LoadDraft of a deleted draft: %v, %v; want gone", st, err)
	}
	r.f.FailNext(http.MethodGet, "/mail/v4/messages/x404", 404, 0, 0)
	if st, err := mail.DraftState(t.Context(), r.c, "x404"); err != nil || st != mail.StateGone {
		t.Errorf("404: %v, %v; want gone", st, err)
	}
	d2 := r.draft(t, clearAddr, m)
	r.f.FailNext(http.MethodGet, "/mail/v4/messages/"+d2.ID, 422, 2001, 0)
	if st, err := mail.DraftState(t.Context(), r.c, d2.ID); err == nil {
		t.Errorf("422/2001: %v, want an error (not gone)", st)
	}
	for range 3 {
		r.f.FailNext(http.MethodGet, "/mail/v4/messages/"+d2.ID, 503, 0, 0)
	}
	if st, err := mail.DraftState(t.Context(), r.c, d2.ID); err == nil {
		t.Errorf("503: %v, want an error (unknown, not draft)", st)
	}
}

func TestDeleteDraftOnlyOwnDraft(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	keep := r.draft(t, clearAddr, m)
	gone := r.draft(t, clearAddr, m)
	if err := mail.DeleteDraft(t.Context(), r.c, gone.ID); err != nil {
		t.Fatal(err)
	}
	puts := r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")
	if len(puts) != 1 {
		t.Fatalf("%d delete calls, want 1", len(puts))
	}
	var body map[string][]string
	if err := json.Unmarshal(puts[0].body, &body); err != nil || len(body) != 1 || len(body["IDs"]) != 1 || body["IDs"][0] != gone.ID {
		t.Errorf("delete body = %s, want {\"IDs\":[%q]}", puts[0].body, gone.ID)
	}
	if st, _ := mail.DraftState(t.Context(), r.c, keep.ID); st != mail.StateDraft {
		t.Errorf("the other draft: %v, want it kept", st)
	}
	if st, _ := mail.DraftState(t.Context(), r.c, gone.ID); st != mail.StateGone {
		t.Errorf("the deleted draft: %v, want gone", st)
	}
	if err := mail.DeleteDraft(t.Context(), r.c, ""); err == nil || len(r.tap.sent(http.MethodPut, "/mail/v4/messages/delete")) != 1 {
		t.Error("an empty ID was sent to the delete")
	}
}

func TestSendDirectRecorded(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for i, to := range []string{r.internal, pgpAddr, clearAddr} {
		m := r.reply(t, to)
		if err := mail.SendDirect(t.Context(), r.c, r.from, r.kr, to, r.lookup(t, to), m); err != nil {
			t.Fatalf("SendDirect to %s: %v", to, err)
		}
		sent := r.f.SentMail()
		if len(sent) != i+1 {
			t.Fatalf("%d emails, want %d", len(sent), i+1)
		}
		got := sent[i]
		if !got.Direct || got.DraftID != "" || got.From != r.from.Email || len(got.To) != 1 || got.To[0] != to {
			t.Errorf("%s: %+v, want a direct send to it", to, got)
		}
		if got.ICS != string(m.ICS) || got.Body != m.Body || got.Subject != m.Subject {
			t.Errorf("%s: ICS %q body %q subject %q, want the reply", to, got.ICS, got.Body, got.Subject)
		}
	}
	if n := len(r.tap.sent(http.MethodPost, "/mail/v4/messages")); n != 0 {
		t.Errorf("%d draft(s) created by direct sends", n)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(r.tap.sent(http.MethodPost, "/mail/v4/messages/send/direct")[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if string(body["AutoSaveContacts"]) != "0" {
		t.Errorf("AutoSaveContacts = %s, want 0", body["AutoSaveContacts"])
	}
}

// A send is single-shot: a 5xx is ambiguous (it may have left), a 4xx a
// definite refusal; neither is sent again, and a draft already sent is not
// sent twice.
func TestSendDraftErrors(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	m := r.reply(t, clearAddr)
	rcp := r.lookup(t, clearAddr)
	d := r.draft(t, clearAddr, m)
	path := "/mail/v4/messages/" + d.ID
	r.f.FailNext(http.MethodPost, path, 502, 0, 0)
	err := mail.SendDraft(t.Context(), r.c, d, r.kr, one(clearAddr, rcp), m)
	if !errors.Is(err, mail.ErrAmbiguous) || errors.Is(err, api.ErrNotSent) {
		t.Errorf("502: %v, want ErrAmbiguous", err)
	}
	r.f.FailNext(http.MethodPost, path, 422, 2001, 0)
	err = mail.SendDraft(t.Context(), r.c, d, r.kr, one(clearAddr, rcp), m)
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Status != 422 || errors.Is(err, mail.ErrAmbiguous) {
		t.Errorf("422: %v, want the refusal, not ambiguous", err)
	}
	if n := len(r.tap.sent(http.MethodPost, path)); n != 2 || len(r.f.SentMail()) != 0 {
		t.Fatalf("%d send request(s), %d email(s); want 2 and none", n, len(r.f.SentMail()))
	}
	if err := mail.SendDraft(t.Context(), r.c, d, r.kr, one(clearAddr, rcp), m); err != nil {
		t.Fatal(err)
	}
	if err := mail.SendDraft(t.Context(), r.c, d, r.kr, one(clearAddr, rcp), m); err == nil || len(r.f.SentMail()) != 1 {
		t.Errorf("a second send of a sent draft: %v, %d email(s); want a refusal and one email", err, len(r.f.SentMail()))
	}
}

func TestCanonicalEmails(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	got, _, err := mail.CanonicalEmails(t.Context(), r.c, []string{"Bob.B+x@gmail.com", "Dan.D@Example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["Bob.B+x@gmail.com"] != "bobb@gmail.com" || got["Dan.D@Example.org"] != "dan.d@example.org" {
		t.Errorf("canonical = %v", got)
	}
	r.f.FailNext(http.MethodGet, "/core/v4/addresses/canonical", http.StatusUnprocessableEntity, 2001, 0)
	if got, _, err := mail.CanonicalEmails(t.Context(), r.c, []string{"bob@gmail.com"}); err == nil {
		t.Errorf("a refused lookup gave %v, want an error", got)
	}
}

// An address Proton refuses in an answer that gives the others' is told
// apart; one the answer leaves out is a failure of the call.
func TestCanonicalEmailsRefusedOneByOne(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.f.SetCanonicalCode("bad@example.org", 2001)
	emails := []string{"Bob.B@gmail.com", "Bad@example.org"}
	got, refused, err := mail.CanonicalEmails(t.Context(), r.c, emails)
	if err != nil {
		t.Fatalf("one address refused: %v, want the others' forms", err)
	}
	if len(got) != 1 || got["Bob.B@gmail.com"] != "bobb@gmail.com" || !slices.Equal(refused, []string{"Bad@example.org"}) {
		t.Errorf("canonical = %v, refused %v", got, refused)
	}
	r.f.SetCanonicalCode("bad@example.org", 0)
	if got, refused, err := mail.CanonicalEmails(t.Context(), r.c, emails); err == nil {
		t.Errorf("an address without an answer: %v, refused %v; want an error", got, refused)
	}
}
