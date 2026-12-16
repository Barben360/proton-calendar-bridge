package mail_test

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

const (
	fwdIDsPath = "/mail/v4/messages"
	fwdICS     = "BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:u1\r\nSUMMARY:Secret title\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
)

// invite is a SimpleLogin invitation delivered at the given time.
func invite(at time.Time) protontest.ForwardedMail {
	return protontest.ForwardedMail{
		Alias: "alias@sl.test", ReverseAlias: "reverse@sl.test", Sender: "boss@org.test",
		Subject: "Invitation: Secret title", ICS: fwdICS, At: at,
	}
}

func ids(l []mail.Listed) []string {
	var out []string
	for _, m := range l {
		out = append(out, m.ID)
	}
	return out
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func TestListForwardedFilters(t *testing.T) {
	r := newRig(t)
	begin := t0.Add(-time.Hour)
	ok := r.f.AddForwarded(r.f.Username, invite(t0))
	notSL := invite(t0.Add(time.Minute))
	notSL.NotSimpleLogin = true
	r.f.AddForwarded(r.f.Username, notSL)
	pdf := invite(t0.Add(2 * time.Minute))
	pdf.MIMEType = "application/pdf"
	r.f.AddForwarded(r.f.Username, pdf)
	spam := invite(t0.Add(3 * time.Minute))
	spam.Spam = true
	r.f.AddForwarded(r.f.Username, spam)
	r.f.AddForwarded(r.f.Username, invite(begin.Add(-time.Minute)))

	got, last, _, err := mail.ListForwarded(t.Context(), r.c, begin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got), []string{ok}) {
		t.Fatalf("listed %v, want only %s", ids(got), ok)
	}
	if !got[0].Time.Equal(t0) {
		t.Errorf("Time = %v, want %v", got[0].Time, t0)
	}
	// The newest one Proton listed is the PDF: Spam is not listed at all.
	if want := t0.Add(2 * time.Minute); !last.Equal(want) {
		t.Errorf("last = %v, want %v", last, want)
	}
}

func TestListForwardedLast(t *testing.T) {
	r := newRig(t)
	begin := t0.Add(-time.Hour)
	if _, last, _, err := mail.ListForwarded(t.Context(), r.c, begin, time.Now); err != nil || !last.Equal(begin) {
		t.Fatalf("nothing listed: last = %v, err = %v; want begin", last, err)
	}
	kept := r.f.AddForwarded(r.f.Username, invite(t0))
	filtered := invite(t0.Add(5 * time.Minute))
	filtered.NotSimpleLogin = true
	r.f.AddForwarded(r.f.Username, filtered)
	got, last, _, err := mail.ListForwarded(t.Context(), r.c, begin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got), []string{kept}) || !last.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("listed %v, last = %v; want [%s], the filtered one's time", ids(got), last, kept)
	}
	// Only filtered messages: nothing kept, last still moves.
	r2 := newRig(t)
	r2.f.AddForwarded(r2.f.Username, filtered)
	got, last, _, err = mail.ListForwarded(t.Context(), r2.c, begin, time.Now)
	if err != nil || len(got) != 0 || !last.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("got %v, last = %v, err = %v", ids(got), last, err)
	}
}

func TestListForwardedPagesOldestFirst(t *testing.T) {
	r := newRig(t)
	var want []string
	for i := range 120 { // added newest first: order is the server's, not insertion's
		want = append(want, r.f.AddForwarded(r.f.Username, invite(t0.Add(time.Duration(119-i)*time.Second))))
	}
	slices.Reverse(want)
	got, last, _, err := mail.ListForwarded(t.Context(), r.c, t0.Add(-time.Hour), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got), want) {
		t.Fatalf("got %d IDs, not the 120 in time order", len(got))
	}
	if n := r.f.Calls(http.MethodGet, fwdIDsPath); n != 3 {
		t.Errorf("%d list requests, want 3", n)
	}
	if !last.Equal(t0.Add(119 * time.Second)) {
		t.Errorf("last = %v", last)
	}
}

func TestListForwardedPagesExactMultiple(t *testing.T) {
	r := newRig(t)
	for i := range 100 {
		r.f.AddForwarded(r.f.Username, invite(t0.Add(time.Duration(i)*time.Second)))
	}
	got, _, _, err := mail.ListForwarded(t.Context(), r.c, t0.Add(-time.Hour), time.Now)
	if err != nil || len(got) != 100 {
		t.Fatalf("got %d, err = %v", len(got), err)
	}
	if n := r.f.Calls(http.MethodGet, fwdIDsPath); n != 3 {
		t.Errorf("%d list requests, want 3: a short (here empty) page says when to stop", n)
	}
}

// A Total too small must not cut the listing short.
func TestListForwardedIgnoresATooSmallTotal(t *testing.T) {
	r := newRig(t)
	for i := range 120 {
		r.f.AddForwarded(r.f.Username, invite(t0.Add(time.Duration(i)*time.Second)))
	}
	r.f.SetForwardedTotal(10)
	got, _, _, err := mail.ListForwarded(t.Context(), r.c, t0.Add(-time.Hour), time.Now)
	if err != nil || len(got) != 120 {
		t.Fatalf("got %d, err = %v; want all 120", len(got), err)
	}
}

// One call reads 20 pages; the next one, from last, goes on to the end.
func TestListForwardedGoesOnAfterTwentyPages(t *testing.T) {
	r := newRig(t)
	begin := t0.Add(-time.Hour)
	early := r.f.AddForwarded(r.f.Username, invite(t0))
	var other []time.Time
	for i := range 1010 {
		other = append(other, t0.Add(time.Duration(i+1)*time.Second))
	}
	r.f.AddOtherMail(r.f.Username, other...)
	late := r.f.AddForwarded(r.f.Username, invite(t0.Add(2000*time.Second)))

	got, last, more, err := mail.ListForwarded(t.Context(), r.c, begin, time.Now)
	if err != nil || !more || !slices.Equal(ids(got), []string{early}) || !last.Equal(t0.Add(999*time.Second)) {
		t.Fatalf("first call: %v, last %v, more %v, err %v; want %s, the 1000th message's time, more", ids(got), last, more, err, early)
	}
	if n := r.f.Calls(http.MethodGet, fwdIDsPath); n != 20 {
		t.Errorf("%d list requests in one call, want 20", n)
	}
	got, last, more, err = mail.ListForwarded(t.Context(), r.c, last, time.Now)
	if err != nil || more || !slices.Equal(ids(got), []string{late}) || !last.Equal(t0.Add(2000*time.Second)) {
		t.Fatalf("second call: %v, last %v, more %v, err %v; want %s, its time, the end", ids(got), last, more, err, late)
	}
}

// Slow pages end a call once 10 seconds are spent, after one page at least.
func TestListForwardedStopsWhenSlow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		page  time.Duration
		pages int
	}{{"4 s a page", 4 * time.Second, 3}, {"a minute a page", time.Minute, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			var other []time.Time
			for i := range 210 {
				other = append(other, t0.Add(time.Duration(i)*time.Second))
			}
			r.f.AddOtherMail(r.f.Username, other...)
			now := func() time.Time { return t0.Add(time.Duration(r.f.Calls(http.MethodGet, fwdIDsPath)) * tc.page) }
			_, last, more, err := mail.ListForwarded(t.Context(), r.c, t0, now)
			if want := t0.Add(time.Duration(50*tc.pages-1) * time.Second); err != nil || !more || !last.Equal(want) {
				t.Fatalf("last %v, more %v, err %v; want %v, more", last, more, err, want)
			}
			if n := r.f.Calls(http.MethodGet, fwdIDsPath); n != tc.pages {
				t.Errorf("%d pages, want %d", n, tc.pages)
			}
		})
	}
}

// A call does not stop on time within the second it began at: the rest of
// that second would never be listed.
func TestListForwardedSlowWithinOneSecond(t *testing.T) {
	r := newRig(t)
	r.f.AddOtherMail(r.f.Username, slices.Repeat([]time.Time{t0}, 110)...)
	id := r.f.AddForwarded(r.f.Username, invite(t0))
	var later []time.Time
	for i := range 100 {
		later = append(later, t0.Add(time.Duration(i+1)*time.Second))
	}
	r.f.AddOtherMail(r.f.Username, later...)
	now := func() time.Time {
		return t0.Add(time.Duration(r.f.Calls(http.MethodGet, fwdIDsPath)) * 12 * time.Second)
	}
	got, last, more, err := mail.ListForwarded(t.Context(), r.c, t0, now)
	if err != nil || !more || !slices.Equal(ids(got), []string{id}) || !last.After(t0) {
		t.Fatalf("listed %v, last %v, more %v, err %v; want %s, a later second, more", ids(got), last, more, err, id)
	}
	if n := r.f.Calls(http.MethodGet, fwdIDsPath); n != 3 {
		t.Errorf("%d pages, want 3: the first one past the second ends the call", n)
	}
}

// A server repeating full pages for ever ends a call after 20 of them.
func TestListForwardedBoundsThePages(t *testing.T) {
	r := newRig(t)
	for i := range 50 {
		r.f.AddForwarded(r.f.Username, invite(t0.Add(time.Duration(i)*time.Second)))
	}
	r.f.RepeatForwardedPage()
	if _, _, more, err := mail.ListForwarded(t.Context(), r.c, t0.Add(-time.Hour), time.Now); err != nil || !more {
		t.Fatalf("more = %v, err = %v; want more", more, err)
	}
	if n := r.f.Calls(http.MethodGet, fwdIDsPath); n != 20 {
		t.Errorf("%d list requests, want 20", n)
	}
}

func TestListForwardedIgnoresFlagged(t *testing.T) {
	r := newRig(t)
	good := r.f.AddForwarded(r.f.Username, invite(t0))
	for i, flags := range []gpa.MessageFlag{
		gpa.MessageFlagDMARCFail, gpa.MessageFlagPhishingAuto, gpa.MessageFlagPhishingManual,
		gpa.MessageFlagPhishingAuto | gpa.MessageFlagPhishingManual,
	} {
		m := invite(t0.Add(time.Duration(i+1) * time.Minute))
		m.Flags = int64(flags)
		r.f.AddForwarded(r.f.Username, m)
	}
	phish := invite(t0.Add(10 * time.Minute))
	phish.Subject = "[Possible phishing attempt] Invitation: Secret title"
	r.f.AddForwarded(r.f.Username, phish)
	got, _, _, err := mail.ListForwarded(t.Context(), r.c, t0.Add(-time.Hour), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got), []string{good}) {
		t.Fatalf("listed %d, want only the unflagged one", len(got))
	}
}

func TestListForwardedKeepsSpamAuto(t *testing.T) {
	r := newRig(t)
	m := invite(t0)
	m.Flags = int64(gpa.MessageFlagSpamAuto)
	id := r.f.AddForwarded(r.f.Username, m)
	got, _, _, err := mail.ListForwarded(t.Context(), r.c, t0.Add(-time.Hour), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got), []string{id}) {
		t.Fatalf("listed %v, want the genuine email Proton auto-flagged", ids(got))
	}
}

func TestListForwardedSendsTheQuery(t *testing.T) {
	r := newRig(t)
	begin := t0.Add(-time.Hour)
	if _, _, _, err := mail.ListForwarded(t.Context(), r.c, begin, time.Now); err != nil {
		t.Fatal(err)
	}
	q := r.tap.queries(http.MethodGet, fwdIDsPath)
	if len(q) != 1 {
		t.Fatalf("%d requests", len(q))
	}
	for k, want := range map[string]string{
		"LabelID": "15", "Attachments": "1", "Begin": strconv.FormatInt(begin.Unix(), 10), "Sort": "Time", "Desc": "0",
		"Page": "0", "PageSize": "50",
	} {
		if got := q[0].Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if q[0].Has("Limit") {
		t.Error("Limit is sent: Proton ignores it")
	}
}

// The fake refuses a list request without LabelID, as Proton's own clients
// never send one; this keeps ListForwarded's request honest.
func TestFakeRefusesAListWithoutLabel(t *testing.T) {
	r := newRig(t)
	var out struct{ Messages []any }
	err := r.c.Get(t.Context(), fwdIDsPath, url.Values{"Attachments": {"1"}, "PageSize": {"50"}}, &out)
	if err == nil {
		t.Error("a list without LabelID was served")
	}
}

func TestReadForwarded(t *testing.T) {
	r := newRig(t)
	m := invite(t0)
	m.ReverseAlias = `"Organiser via SimpleLogin" <reverse@sl.test>`
	m.Sender = `Boss Name <boss@org.test>`
	id := r.f.AddForwarded(r.f.Username, m)
	got, err := mail.ReadForwarded(t.Context(), r.c, id, map[string]*crypto.KeyRing{r.from.ID: r.kr})
	if err != nil {
		t.Fatal(err)
	}
	want := mail.Forwarded{
		ID: id, AddressID: r.from.ID, Alias: "alias@sl.test", ReverseAlias: "reverse@sl.test",
		Sender: "boss@org.test", Time: t0, ICS: []byte(fwdICS),
	}
	if got.ID != want.ID || got.AddressID != want.AddressID || got.Alias != want.Alias ||
		got.ReverseAlias != want.ReverseAlias || got.Sender != want.Sender || !got.Time.Equal(want.Time) ||
		string(got.ICS) != fwdICS {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestReadForwardedApplicationICS(t *testing.T) {
	r := newRig(t)
	m := invite(t0)
	m.MIMEType = "Application/ICS; name=invite.ics"
	id := r.f.AddForwarded(r.f.Username, m)
	got, err := mail.ReadForwarded(t.Context(), r.c, id, map[string]*crypto.KeyRing{r.from.ID: r.kr})
	if err != nil || string(got.ICS) != fwdICS {
		t.Fatalf("got %q, err = %v", got.ICS, err)
	}
}

func TestParseForwardedHeader(t *testing.T) {
	const one = "From: A <a@x.test>\r\nX-SimpleLogin-Original-From: org@x.test\r\nX-SimpleLogin-Envelope-To: al@sl.test\r\nReply-To: r@sl.test\r\n"
	const noReply = "X-SimpleLogin-Original-From: org@x.test\r\nX-SimpleLogin-Envelope-To: al@sl.test\r\n\r\n"
	for _, tc := range []struct {
		name, raw, alias, reverse, sender string
	}{
		{"original from wins", "From: A <a@x.test>\r\nX-SimpleLogin-Original-From: Org <org@x.test>\r\nX-SimpleLogin-Envelope-To: al@sl.test\r\nReply-To: r@sl.test\r\n\r\n", "al@sl.test", "r@sl.test", "org@x.test"},
		{"from when no original", "From: Bob <bob@x.test>\r\nX-SimpleLogin-Envelope-To: al@sl.test\r\n\r\n", "al@sl.test", "", "bob@x.test"},
		{"nothing", "Subject: hi\r\n\r\n", "", "", ""},
		{"not an address", "X-SimpleLogin-Envelope-To: not an address\r\nReply-To: ???\r\n\r\n", "", "", ""},
		{"not a header", "\x00\x01 garbage", "", "", ""},
		{"two aliases", one + "X-SimpleLogin-Envelope-To: other@sl.test\r\n\r\n", "", "", ""},
		{"two original senders", one + "X-SimpleLogin-Original-From: evil@x.test\r\n\r\n", "", "", ""},
		{"two reply addresses", one + "reply-to: evil@sl.test\r\n\r\n", "", "", ""},
		{"two senders", one + "From: evil@x.test\r\n\r\n", "", "", ""},
		{"one sent twice the same", one + "Reply-To: r@sl.test\r\n\r\n", "", "", ""},
		{"no reply address: the sender's, rewritten", "From: Org <r@sl.test>\r\n" + noReply, "al@sl.test", "r@sl.test", "org@x.test"},
		{"no reply address, the sender not rewritten", "From: Org@x.test\r\n" + noReply, "al@sl.test", "", "org@x.test"},
		{"no reply address, an original sender that does not read", "From: r@sl.test\r\nX-SimpleLogin-Original-From: ???\r\nX-SimpleLogin-Envelope-To: al@sl.test\r\n\r\n", "al@sl.test", "", "r@sl.test"},
		{"several reply addresses", "From: r@sl.test\r\nReply-To: a@sl.test, b@sl.test\r\n" + noReply, "al@sl.test", "", "org@x.test"},
		{"an empty reply address", "From: r@sl.test\r\nReply-To: \r\n" + noReply, "al@sl.test", "", "org@x.test"},
		{"two of another header", one + "Received: a\r\nReceived: b\r\n\r\n", "al@sl.test", "r@sl.test", "org@x.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, rv, s := mail.ParseForwardedHeader(tc.raw)
			if a != tc.alias || rv != tc.reverse || s != tc.sender {
				t.Fatalf("got %q %q %q, want %q %q %q", a, rv, s, tc.alias, tc.reverse, tc.sender)
			}
		})
	}
}

func TestPickCalendar(t *testing.T) {
	att := func(typ string) mail.Attachment { return mail.Attachment{ID: typ, MIMEType: typ} }
	for _, tc := range []struct {
		name string
		in   []mail.Attachment
		want string // the ID, "" for none
	}{
		{"calendar", []mail.Attachment{att("text/calendar")}, "text/calendar"},
		{"ics", []mail.Attachment{att("application/ics")}, "application/ics"},
		{"both: text/calendar wins", []mail.Attachment{att("application/ics"), att("text/calendar")}, "text/calendar"},
		{"case and parameters", []mail.Attachment{att("Text/Calendar; method=REQUEST; charset=utf-8")}, "Text/Calendar; method=REQUEST; charset=utf-8"},
		{"other types", []mail.Attachment{att("application/pdf"), att("text/plain")}, ""},
		{"none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mail.PickCalendar(tc.in)
			if ok != (tc.want != "") || got.ID != tc.want {
				t.Fatalf("got %q, %v; want %q", got.ID, ok, tc.want)
			}
		})
	}
}

func TestReadForwardedUnusable(t *testing.T) {
	r := newRig(t)
	good := map[string]*crypto.KeyRing{r.from.ID: r.kr}
	big := invite(t0)
	big.ICS = strings.Repeat("X", mail.MaxCalendarSize+1)
	noAlias := invite(t0)
	noAlias.Alias = ""
	pdf := invite(t0)
	pdf.MIMEType = "application/pdf"
	ok := invite(t0)
	for _, tc := range []struct {
		name string
		m    protontest.ForwardedMail
		keys map[string]*crypto.KeyRing
		// downloads: whether the attachment is fetched
		downloads bool
	}{
		{"no alias header", noAlias, good, false},
		{"no calendar file", pdf, good, false},
		{"over 1 MiB", big, good, false},
		{"another key", ok, map[string]*crypto.KeyRing{r.from.ID: r.f.OtherAddressKeyRing()}, true},
		{"no key for the address", ok, map[string]*crypto.KeyRing{"other": r.kr}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := r.f.AddForwarded(r.f.Username, tc.m)
			before := r.f.Calls(http.MethodGet, "/mail/v4/attachments/")
			_, err := mail.ReadForwarded(t.Context(), r.c, id, tc.keys)
			if !errors.Is(err, mail.ErrUnusable) {
				t.Fatalf("err = %v, want ErrUnusable", err)
			}
			if got := r.f.Calls(http.MethodGet, "/mail/v4/attachments/") - before; (got > 0) != tc.downloads {
				t.Errorf("%d attachment downloads, want downloads = %v", got, tc.downloads)
			}
			for _, secret := range []string{"alias@", "reverse@", "boss@", "Secret title", "Invitation"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error %q holds %q", err, secret)
				}
			}
		})
	}
}

func TestReadForwardedGone(t *testing.T) {
	r := newRig(t)
	keys := map[string]*crypto.KeyRing{r.from.ID: r.kr}
	if _, err := mail.ReadForwarded(t.Context(), r.c, "nope", keys); !errors.Is(err, mail.ErrMessageGone) {
		t.Errorf("unknown message: err = %v, want ErrMessageGone", err)
	}
	id := r.f.AddForwarded(r.f.Username, invite(t0))
	r.f.FailNext(http.MethodGet, "/mail/v4/messages/"+id, http.StatusNotFound, 0, 0)
	if _, err := mail.ReadForwarded(t.Context(), r.c, id, keys); !errors.Is(err, mail.ErrMessageGone) {
		t.Errorf("404: err = %v, want ErrMessageGone", err)
	}
	// Gone between the message and its attachment.
	id = r.f.AddForwarded(r.f.Username, invite(t0))
	r.f.FailNext(http.MethodGet, "/mail/v4/attachments/"+strings.Replace(id, "fwd", "fwdatt", 1), http.StatusUnprocessableEntity, 2501, 0)
	if _, err := mail.ReadForwarded(t.Context(), r.c, id, keys); !errors.Is(err, mail.ErrMessageGone) {
		t.Errorf("attachment gone: err = %v, want ErrMessageGone", err)
	}
}

func TestReadForwardedFailureIsNotUnusable(t *testing.T) {
	r := newRig(t)
	id := r.f.AddForwarded(r.f.Username, invite(t0))
	r.f.FailNext(http.MethodGet, "/mail/v4/messages/"+id, http.StatusForbidden, 9101, 0)
	_, err := mail.ReadForwarded(t.Context(), r.c, id, map[string]*crypto.KeyRing{r.from.ID: r.kr})
	if err == nil || errors.Is(err, mail.ErrUnusable) || errors.Is(err, mail.ErrMessageGone) {
		t.Fatalf("err = %v: a refusal is neither permanent nor gone", err)
	}
}

func TestReadForwardedNeverReadsBody(t *testing.T) {
	// The fake's body is not a message anyone could open: reading still works,
	// and only the message and the attachment are asked for.
	r := newRig(t)
	id := r.f.AddForwarded(r.f.Username, invite(t0))
	got, err := mail.ReadForwarded(t.Context(), r.c, id, map[string]*crypto.KeyRing{r.from.ID: r.kr})
	if err != nil || string(got.ICS) != fwdICS {
		t.Fatalf("got %q, err = %v", got.ICS, err)
	}
	if n := len(r.tap.sent(http.MethodGet, "/mail/v4/messages/"+id)); n != 1 {
		t.Errorf("%d message reads, want 1", n)
	}
	if n := len(r.tap.sent(http.MethodGet, "/mail/v4/attachments/"+strings.Replace(id, "fwd", "fwdatt", 1))); n != 1 {
		t.Errorf("%d attachment downloads, want 1", n)
	}
}
