package probe_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/lab/labtest"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/probe"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/record"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

const rsvpOrganizer = "olive-organizer@example.test"

// rsvpRig is a lab session on a fake whose calendar holds an invitation
// from an external organizer to the lab account: auto-added (its key
// wrapped to the address key) when autoAdded.
type rsvpRig struct {
	f              *labtest.Front
	s              *session.Session
	cal, ev, email string
}

func newRSVPRig(t *testing.T, autoAdded bool) rsvpRig {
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
	email := ""
	for _, a := range addrs {
		if strings.HasPrefix(a.Email, labtest.User+"@") {
			email = a.Email
		}
	}
	ev := f.Backend.AddEvent(cal, protontest.Event{
		UID: "rsvp-probe@example.test", Start: 1797000000, End: 1797003600, AddressKeyPacket: autoAdded,
		Card: "DTSTAMP:20261201T000000Z\r\nDTSTART:20261218T090000Z\r\nDTEND:20261218T100000Z\r\n" +
			"SUMMARY:Secret kick-off\r\nORGANIZER;CN=Olive:mailto:" + rsvpOrganizer +
			"\r\nATTENDEE;X-PM-TOKEN=tokme;PARTSTAT=NEEDS-ACTION:mailto:" + email +
			"\r\nATTENDEE;X-PM-TOKEN=tokother;PARTSTAT=ACCEPTED:mailto:other@example.test",
	})
	return rsvpRig{f: f, s: s, cal: cal, ev: ev, email: email}
}

func (r rsvpRig) opts(transport string) probe.RSVPOptions {
	return probe.RSVPOptions{CalendarID: r.cal, EventID: r.ev, Answer: "accepted", Transport: transport,
		Username: labtest.User, Password: []byte(labtest.Pass), Limiter: rate.NewLimiter(rate.Inf, 1)}
}

// index is the position in the front's log of the first request from
// "from" on whose method is method and whose path matches.
func index(t *testing.T, f *labtest.Front, from int, method string, match func(string) bool) int {
	t.Helper()
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for i := from; i < len(f.Log); i++ {
		if f.Log[i].Method == method && match(f.Log[i].Path) {
			return i
		}
	}
	return -1
}

// The probe answers an auto-added invitation in the order of the design
// (§6.3): the upgrade, then the REPLY through a draft, then the attendees
// PUT; and its recordings hold neither an address nor the subject.
func TestRSVPProbeOrder(t *testing.T) {
	t.Parallel()
	r := newRSVPRig(t, true)
	rec := &record.Recorder{Dir: t.TempDir()}
	start := len(r.f.Log)

	res, err := probe.RSVP(t.Context(), r.s, rec, r.opts("drafts"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Upgrade.OK() || !res.Reply.OK() || !res.Attendee.OK() || res.DraftStateAfter != "sent" {
		t.Fatalf("result = %+v, want every step done and the draft sent", res)
	}
	up := index(t, r.f, start, "PUT", func(p string) bool { return strings.HasSuffix(p, "/events/"+r.ev+"/upgrade") })
	draft := index(t, r.f, start, "POST", func(p string) bool { return p == "/mail/v4/messages" })
	att := index(t, r.f, start, "POST", func(p string) bool { return p == "/mail/v4/attachments" })
	send := index(t, r.f, start, "POST", func(p string) bool {
		return strings.HasPrefix(p, "/mail/v4/messages/") && !strings.HasSuffix(p, "/send/direct")
	})
	put := index(t, r.f, start, "PUT", func(p string) bool { return strings.Contains(p, "/events/"+r.ev+"/attendees/") })
	if up < 0 || draft < up || att < draft || send < att || put < send {
		t.Errorf("order: upgrade %d, draft %d, attachment %d, send %d, attendees PUT %d; want increasing", up, draft, att, send, put)
	}

	sent := r.f.Backend.SentMail()
	if len(sent) != 1 || sent[0].Direct || len(sent[0].To) != 1 || sent[0].To[0] != rsvpOrganizer || sent[0].From != r.email ||
		!strings.Contains(sent[0].ICS, "METHOD:REPLY") || !strings.Contains(sent[0].ICS, "PARTSTAT=ACCEPTED:mailto:"+r.email) {
		t.Fatalf("sent = %+v, want one REPLY from the account to the organizer", sent)
	}
	calls := r.f.Backend.AttendeeCalls()
	if len(calls) != 1 || calls[0].Status != events.StatusAccepted || calls[0].EventID != r.ev {
		t.Errorf("attendee calls = %+v, want the account's status set to accepted", calls)
	}
	if !res.RowAfter.HasSharedKeyPacket || res.RowAfter.HasAddressKeyPacket {
		t.Errorf("row after = %+v, want it upgraded", res.RowAfter)
	}
	var accepted bool
	for _, a := range res.RowAfter.Attendees {
		accepted = accepted || a.Status == events.StatusAccepted
	}
	if !accepted || res.Scheme != "clear" {
		t.Errorf("row after = %+v, scheme %q; want an accepted attendee and a clear send", res.RowAfter, res.Scheme)
	}

	files, _ := filepath.Glob(filepath.Join(rec.Dir, "*.json"))
	if len(files) < 4 {
		t.Fatalf("recorded %v, want the upgrade, the reply, the attendees PUT and the row after", files)
	}
	forbidden := []string{rsvpOrganizer, r.email, "Secret kick-off", "Accepted:", r.cal, r.ev, sent[0].DraftID, labtest.Pass}
	for _, name := range files {
		b, _ := os.ReadFile(name)
		for _, leak := range forbidden {
			if strings.Contains(string(b), leak) {
				t.Errorf("%s holds %q", filepath.Base(name), leak)
			}
		}
	}
}

// On a row that is not auto-added there is nothing to upgrade: the step
// is skipped and the probe goes on with the REPLY, here by send/direct.
func TestRSVPProbeSkipsUpgradeAndSendsDirect(t *testing.T) {
	t.Parallel()
	r := newRSVPRig(t, false)
	res, err := probe.RSVP(t.Context(), r.s, nil, r.opts("direct"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Upgrade.Skipped == "" || len(r.f.Backend.UpgradeCalls()) != 0 {
		t.Errorf("upgrade = %+v with %d call(s), want skipped and none", res.Upgrade, len(r.f.Backend.UpgradeCalls()))
	}
	sent := r.f.Backend.SentMail()
	if !res.Reply.OK() || len(sent) != 1 || !sent[0].Direct || res.DraftStateAfter != "" {
		t.Errorf("reply %+v, sent %+v, draft state %q; want one direct send and no draft state", res.Reply, sent, res.DraftStateAfter)
	}
	if !res.Attendee.OK() || len(r.f.Backend.AttendeeCalls()) != 1 {
		t.Errorf("attendee = %+v, want the status written", res.Attendee)
	}
}

// A REPLY that does not leave stops the probe before the status is
// written: Proton's apps write it only once the email is sent.
func TestRSVPProbeStopsWhenTheReplyFails(t *testing.T) {
	t.Parallel()
	r := newRSVPRig(t, false)
	r.f.Backend.FailNext("POST", "/mail/v4/messages/send/direct", 422, 2001, 0)
	res, err := probe.RSVP(t.Context(), r.s, nil, r.opts("direct"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply.Status != 422 || res.Reply.Code != 2001 || res.Attendee.Skipped == "" || len(r.f.Backend.AttendeeCalls()) != 0 {
		t.Errorf("reply %+v, attendee %+v, %d attendee call(s); want the refusal and no status write",
			res.Reply, res.Attendee, len(r.f.Backend.AttendeeCalls()))
	}
}

// A draft whose send is refused (a 4xx: it definitely did not leave) is
// deleted (design F5); one whose send is ambiguous (a 5xx) is kept, its
// state recorded.
func TestRSVPProbeDeletesTheDraftOfARefusedSend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		state  string
	}{
		{"refused", 422, "gone"},
		{"ambiguous", 502, "draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRSVPRig(t, false)
			var draftID string // the backends are pooled: other tests' messages may be in the mailbox
			r.f.Mu.Lock()
			r.f.Intercept = func(method, path string, _ []byte) (labtest.Reply, bool) {
				if method == "POST" && strings.HasPrefix(path, "/mail/v4/messages/") && path != "/mail/v4/messages/send/direct" {
					draftID = strings.TrimPrefix(path, "/mail/v4/messages/")
					return labtest.R(tc.status, `{"Code":2001,"Error":"refused"}`), true
				}
				return labtest.Reply{}, false
			}
			r.f.Mu.Unlock()
			res, err := probe.RSVP(t.Context(), r.s, nil, r.opts("drafts"))
			if err != nil {
				t.Fatal(err)
			}
			if res.Reply.Status != tc.status || res.Attendee.Skipped == "" || len(r.f.Backend.SentMail()) != 0 || draftID == "" {
				t.Fatalf("reply %+v, attendee %+v, %d sent, draft %q; want the failure and nothing else",
					res.Reply, res.Attendee, len(r.f.Backend.SentMail()), draftID)
			}
			if res.DraftStateAfter != tc.state {
				t.Errorf("draft state after = %q, want %q", res.DraftStateAfter, tc.state)
			}
			c, err := r.s.API(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if st, err := mail.DraftState(t.Context(), c, draftID); err != nil || st.String() != tc.state {
				t.Errorf("the probe's draft reads %v (%v), want %s", st, err, tc.state)
			}
		})
	}
}
