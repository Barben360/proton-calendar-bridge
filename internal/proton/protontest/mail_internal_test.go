package protontest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gpa "github.com/ProtonMail/go-proton-api"
	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// inProcess serves f without a connection, and counts the emails recorded
// when the answer to a draft's send begins.
type inProcess struct {
	f    *Fake
	seen []int
}

type watchedWriter struct {
	*httptest.ResponseRecorder
	began func()
}

func (w *watchedWriter) WriteHeader(code int) { w.began(); w.ResponseRecorder.WriteHeader(code) }

func (p *inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	w := &watchedWriter{httptest.NewRecorder(), func() {
		if id, ok := strings.CutPrefix(r.URL.Path, "/mail/v4/messages/"); ok && r.Method == http.MethodPost && id != "" {
			p.seen = append(p.seen, len(p.f.SentMail()))
		}
	}}
	if r.Body == nil {
		r.Body = http.NoBody
	}
	p.f.serve(w, r)
	return w.Result(), nil
}

// A client that has its send's answer finds the email in SentMail.
func TestSentMailIsRecordedBeforeTheAnswer(t *testing.T) {
	t.Parallel()
	f := New(t, Options{})
	p := &inProcess{f: f}
	c := api.New(f.Login(t, f.Username), api.Options{BaseURL: f.URL, Limiter: rate.NewLimiter(rate.Inf, 1), HTTP: &http.Client{Transport: p}})
	_, addrs, err := keys.Fetch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	to := []mail.Addressee{{Email: "ann@example.org", Recipient: mail.Recipient{Scheme: gpa.ClearScheme}}}
	m := mail.Message{Subject: "Hello", Body: "Hello", ICS: []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"), Method: "REPLY"}
	d, err := mail.CreateDraft(t.Context(), c, addrs[0], f.AddressKeyRing(), to, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := mail.AttachICS(t.Context(), c, f.AddressKeyRing(), &d, m); err != nil {
		t.Fatal(err)
	}
	if err := mail.SendDraft(t.Context(), c, d, f.AddressKeyRing(), to, m); err != nil {
		t.Fatal(err)
	}
	if len(p.seen) != 1 || p.seen[0] != 1 {
		t.Errorf("emails recorded as each send's answer began: %v, want [1]", p.seen)
	}
}
