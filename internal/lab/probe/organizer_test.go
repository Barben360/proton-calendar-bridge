package probe_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/lab/labtest"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/probe"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/record"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

const externalGuest = "erin-external@example.test"

// organizerRig is a lab session on a fake with an empty calendar and a
// Proton guest, another user of the fake.
type organizerRig struct {
	f                  *labtest.Front
	s                  *session.Session
	cal, email, proton string
}

func newOrganizerRig(t *testing.T) organizerRig {
	t.Helper()
	f := labtest.NewFront(t, &labtest.Front{})
	cal := f.Backend.AddCalendar(labtest.User, protontest.Calendar{Name: "Personal"})
	s := resumed(t, f)
	c, err := s.API(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, addrs, err := keys.Fetch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	r := organizerRig{f: f, s: s, cal: cal}
	for _, a := range addrs {
		if strings.HasPrefix(a.Email, labtest.User+"@") {
			r.email = a.Email
		}
	}
	f.Backend.AddUser("guest", "guest-pass-not-a-secret")
	r.proton = "guest@" + strings.SplitN(r.email, "@", 2)[1]
	return r
}

func (r organizerRig) opts() probe.OrganizerOptions {
	return probe.OrganizerOptions{CalendarID: r.cal, Username: labtest.User, Password: []byte(labtest.Pass),
		Limiter: rate.NewLimiter(rate.Inf, 1), Now: func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) }}
}

func (r organizerRig) invite(noKey bool) probe.OrganizerInviteOptions {
	return probe.OrganizerInviteOptions{OrganizerOptions: r.opts(), Title: "pcb-e24 kick-off", NoSessionKey: noKey,
		Start:  time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC),
		Guests: []probe.Guest{{Role: "proton", Email: r.proton}, {Role: "external", Email: externalGuest}}}
}

// The meeting is created without guests, one REQUEST goes to both, and only
// then are the guests written, the Proton one alone with the event's key
// (the fake opens that packet with the guest's key).
func TestOrganizerInviteOrder(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	rec := &record.Recorder{Dir: t.TempDir()}
	start := len(r.f.Log)
	res, err := probe.OrganizerInvite(t.Context(), r.s, rec, r.invite(false))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Create.OK() || !res.Email.OK() || !res.AddGuests.OK() || res.DraftStateAfter != "sent" {
		t.Fatalf("result = %+v, want every step done", res)
	}
	if res.Schemes["proton"] != "internal" || res.Schemes["external"] != "clear" {
		t.Errorf("schemes = %v", res.Schemes)
	}
	if len(res.Row.Attendees) != 2 || res.Row.IsOrganizer != 1 || res.Row.ID == "" {
		t.Errorf("row read back = %+v, want the account's own meeting with two guests", res.Row)
	}

	calls := r.f.Backend.SyncCalls()
	if len(calls) != 2 {
		t.Fatalf("%d sync calls, want the create and the update", len(calls))
	}
	create, update := calls[0].Body.Events[0].Event, calls[1].Body.Events[0].Event
	if len(create.Attendees) != 0 || len(create.AttendeesEventContent) != 0 || len(create.AddedProtonAttendees) != 0 {
		t.Errorf("the create already carries guests: %+v", create)
	}
	if len(update.Attendees) != 2 || len(update.AttendeesEventContent) != 1 ||
		len(update.AddedProtonAttendees) != 1 || update.AddedProtonAttendees[0].Email != r.proton {
		t.Errorf("the update = %+v, want two guests and the Proton one's key alone", update)
	}
	send := index(t, r.f, start, "POST", func(p string) bool { return strings.HasPrefix(p, "/mail/v4/messages/") })
	first := index(t, r.f, start, "PUT", func(p string) bool { return strings.HasSuffix(p, "/events/sync") })
	second := index(t, r.f, first+1, "PUT", func(p string) bool { return strings.HasSuffix(p, "/events/sync") })
	if first < 0 || send < first || second < send {
		t.Errorf("order: create %d, send %d, guests %d; want increasing", first, send, second)
	}

	sent := r.f.Backend.SentMail()
	if len(sent) != 1 || len(sent[0].To) != 2 {
		t.Fatalf("sent = %+v, want one email to both guests", sent)
	}
	for _, email := range []string{r.proton, externalGuest} {
		ics := unfold(sent[0].Opened[email].ICS)
		for _, want := range []string{"METHOD:REQUEST", "X-PM-SESSION-KEY:", "X-PM-SHARED-EVENT-ID:", "BEGIN:VTIMEZONE",
			"DTSTART;TZID=Europe/Paris:20261228T100000", "PARTSTAT=NEEDS-ACTION"} {
			if !strings.Contains(ics, want) {
				t.Errorf("the ICS a guest opens lacks %q:\n%s", want, ics)
			}
		}
	}

	files, _ := filepath.Glob(filepath.Join(rec.Dir, "*.json"))
	if len(files) != 3 {
		t.Errorf("recorded %v, want the create, the request and the guests", files)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{r.proton, externalGuest, r.email, "kick-off", res.Row.ID} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%s holds %q", f, secret)
			}
		}
	}
}

func unfold(s string) string { return strings.ReplaceAll(s, "\r\n ", "") }

func TestOrganizerInviteWithoutSessionKey(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	res, err := probe.OrganizerInvite(t.Context(), r.s, nil, r.invite(true))
	if err != nil || !res.AddGuests.OK() || res.SessionKeySent {
		t.Fatalf("%+v, %v; want every step done without the key", res, err)
	}
	if ics := unfold(r.f.Backend.SentMail()[0].ICS); strings.Contains(ics, "X-PM-SESSION-KEY") || !strings.Contains(ics, "X-PM-SHARED-EVENT-ID:") {
		t.Errorf("ICS = %s; want the shared event ID and no session key", ics)
	}
	if up := r.f.Backend.SyncCalls()[1].Body.Events[0].Event; len(up.AddedProtonAttendees) != 1 {
		t.Errorf("the Proton guest did not get the key on the row: %+v", up)
	}
}

// An email Proton refuses leaves the meeting without guests, its row told.
func TestOrganizerInviteRefusedEmail(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	r.f.Backend.FailNext(http.MethodPost, "/mail/v4/messages", 422, 2001, 0)
	res, err := probe.OrganizerInvite(t.Context(), r.s, nil, r.invite(false))
	if err != nil {
		t.Fatal(err)
	}
	if res.Email.OK() || res.AddGuests.Skipped == "" || res.Row.ID == "" || len(res.Row.Attendees) != 0 {
		t.Errorf("result = %+v, want no guest written and the row's ID", res)
	}
	if n := len(r.f.Backend.SyncCalls()); n != 1 {
		t.Errorf("%d sync calls, want the create alone", n)
	}
}

// Nothing is written when a guest is unreachable or the options are wrong.
func TestOrganizerInviteRefusals(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	r.f.Backend.SetUnreachable("gone@example.test")
	for name, spoil := range map[string]func(*probe.OrganizerInviteOptions){
		"title":       func(o *probe.OrganizerInviteOptions) { o.Title = "Kick-off" },
		"no guest":    func(o *probe.OrganizerInviteOptions) { o.Guests = nil },
		"past":        func(o *probe.OrganizerInviteOptions) { o.Start = o.Now().Add(-time.Hour) },
		"calendar":    func(o *probe.OrganizerInviteOptions) { o.CalendarID = "other" },
		"unreachable": func(o *probe.OrganizerInviteOptions) { o.Guests[1].Email = "gone@example.test" },
	} {
		o := r.invite(false)
		spoil(&o)
		if _, err := probe.OrganizerInvite(t.Context(), r.s, nil, o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if n, m := len(r.f.Backend.SyncCalls()), len(r.f.Backend.SentMail()); n != 0 || m != 0 {
		t.Errorf("%d writes and %d emails from refused calls", n, m)
	}
}

func TestOrganizerCancel(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	inv, err := probe.OrganizerInvite(t.Context(), r.s, nil, r.invite(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.OrganizerCancel(t.Context(), r.s, nil, r.opts(), inv.Row.ID, "000000000000"); err == nil {
		t.Error("a wrong UID hash is accepted")
	}
	if n := len(r.f.Backend.SentMail()); n != 1 {
		t.Fatalf("%d emails after a refused cancel, want the invitation alone", n)
	}
	res, err := probe.OrganizerCancel(t.Context(), r.s, nil, r.opts(), inv.Row.ID, inv.Row.UID)
	if err != nil || !res.Email.OK() || !res.Delete.OK() {
		t.Fatalf("%+v, %v; want the email sent and the row deleted", res, err)
	}
	sent := r.f.Backend.SentMail()
	if len(sent) != 2 || len(sent[1].To) != 2 {
		t.Fatalf("sent = %+v, want one CANCEL to both guests", sent)
	}
	ics := unfold(sent[1].Opened[externalGuest].ICS)
	for _, want := range []string{"METHOD:CANCEL", "SEQUENCE:1\r\n", "ATTENDEE:mailto:" + r.proton, "ATTENDEE:mailto:" + externalGuest} {
		if !strings.Contains(ics, want) {
			t.Errorf("the CANCEL lacks %q:\n%s", want, ics)
		}
	}
	if strings.Contains(ics, "SESSION-KEY") || strings.Count(ics, "SEQUENCE:") != 1 {
		t.Errorf("CANCEL = %s", ics)
	}
	rows, err := probe.InvitationRows(t.Context(), r.s, nil, r.cal, time.Unix(0, 0))
	if err != nil || len(rows) != 0 {
		t.Errorf("rows left = %+v, %v; want none", rows, err)
	}
}

// A CANCEL that did not leave deletes nothing.
func TestOrganizerCancelRefusedEmail(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	inv, err := probe.OrganizerInvite(t.Context(), r.s, nil, r.invite(false))
	if err != nil {
		t.Fatal(err)
	}
	r.f.Backend.FailNext(http.MethodPost, "/mail/v4/messages", 422, 2001, 0)
	res, err := probe.OrganizerCancel(t.Context(), r.s, nil, r.opts(), inv.Row.ID, inv.Row.UID)
	if err != nil || res.Email.OK() || res.Delete.Skipped == "" {
		t.Fatalf("%+v, %v; want the delete skipped", res, err)
	}
	if rows, err := probe.InvitationRows(t.Context(), r.s, nil, r.cal, time.Unix(0, 0)); err != nil || len(rows) != 1 {
		t.Errorf("rows = %+v, %v; want the meeting kept", rows, err)
	}
}

func TestOrganizerLookups(t *testing.T) {
	t.Parallel()
	const guest = "guest@example.test"
	f := labtest.NewFront(t, &labtest.Front{Replies: map[string]labtest.Reply{
		"GET /core/v4/keys": labtest.R(422, `{"Code":33102,"Error":"no such address"}`),
		"GET /calendar/v1/" + guest + "/busy-schedule": labtest.R(200,
			`{"Code":1000,"BusySchedule":{"IsDataAccessible":true,"BusyTimeSlots":[{"Start":1797000000,"End":1797003600}]}}`),
	}})
	s := resumed(t, f)
	rec := &record.Recorder{Dir: t.TempDir()}
	from := time.Unix(1797000000, 0)
	res, err := probe.OrganizerLookups(t.Context(), s, rec, rate.NewLimiter(rate.Inf, 1), guest, from, from.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res.Missing.Status != 422 || res.Missing.Code != 33102 || res.MissingVerdict != "unreachable" || res.NoDomain.Code != 33102 {
		t.Errorf("lookups = %+v, want 422/33102 unreachable", res)
	}
	if !res.Busy.OK() || res.IsDataAccessible == nil || !*res.IsDataAccessible || res.Slots != 1 || strings.Join(res.SlotFields, " ") != "End Start" {
		t.Errorf("busy schedule = %+v", res)
	}
	b, err := json.Marshal(res)
	if err != nil || strings.Contains(string(b), "1797") || strings.Contains(string(b), guest) {
		t.Errorf("the result holds a time or the address: %s, %v", b, err)
	}
}

// A guest's token is computed from Proton's canonical address, on the row
// and in the email alike: with the address as typed, Proton does not find
// the guest when they answer (E24a, a Gmail address with a dot).
func TestOrganizerInviteCanonicalTokens(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	o := r.invite(false)
	const typed, canonical = "Erin.External+pcb@gmail.com", "erinexternal@gmail.com"
	o.Guests[1].Email = typed
	res, err := probe.OrganizerInvite(t.Context(), r.s, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.CanonicalDiffers["external"] || res.CanonicalDiffers["proton"] {
		t.Errorf("canonical differs = %v, want the external guest's alone", res.CanonicalDiffers)
	}
	ics := unfold(r.f.Backend.SentMail()[0].Opened[strings.ToLower(typed)].ICS)
	_, uid, _ := strings.Cut(ics, "\r\nUID:")
	uid, _, _ = strings.Cut(uid, "\r\n")
	want := mail.AttendeeToken(uid, canonical)
	if !strings.Contains(ics, "X-PM-TOKEN="+want) {
		t.Errorf("the email lacks the canonical token:\n%s", ics)
	}
	calls := r.f.Backend.SyncCalls()
	if got := calls[1].Body.Events[0].Event.Attendees; len(got) != 2 || got[1].Token != want {
		t.Errorf("the row's guests = %+v, want the second token %s", got, want)
	}
}

// Without the canonical addresses nothing is created and nothing is sent.
func TestOrganizerInviteCanonicalLookupFails(t *testing.T) {
	t.Parallel()
	r := newOrganizerRig(t)
	r.f.Backend.FailNext(http.MethodGet, "/core/v4/addresses/canonical", http.StatusUnprocessableEntity, 2001, 0)
	if _, err := probe.OrganizerInvite(t.Context(), r.s, nil, r.invite(false)); err == nil {
		t.Fatal("no error")
	}
	if n, m := len(r.f.Backend.SyncCalls()), len(r.f.Backend.SentMail()); n != 0 || m != 0 {
		t.Errorf("%d event writes and %d emails, want none", n, m)
	}
}
