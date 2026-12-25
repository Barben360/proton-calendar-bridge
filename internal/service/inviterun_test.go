package service_test

// The sending run of a meeting's save (design 2026-12-20-invites §8), over
// CalDAV against the fake Proton: what its guests receive, what Proton holds
// after it, and what the journal and the activity keep.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

const dora = "dora@proton.local" // a Proton address (withDora)

func withDora(f *protontest.Fake, _ string) { f.AddUser("dora", "password") }

// emails are the emails sent, in order, as OnTell names them.
func (a *inviteRig) emails() []string {
	var out []string
	for _, m := range a.f.SentMail() {
		prefix, _, _ := strings.Cut(m.Subject, ":")
		kind := map[string]string{"Invitation": "request", "Updated": "update", "Cancelled": "cancel"}[prefix]
		out = append(out, kind+":"+strings.Join(m.To, ","))
	}
	return out
}

// line is the value of the first line of ics called name, "" for none.
func line(ics, name string) string {
	for _, l := range strings.Split(unfold(ics), "\r\n") {
		if head, value, _ := strings.Cut(l, ":"); head == name || strings.HasPrefix(head, name+";") {
			return value
		}
	}
	return ""
}

// held is a row of the meeting as Proton holds it, opened.
type held struct {
	id, shared string
	ev         ical.Component
	statuses   map[string]int // by guest
}

func (h held) value(name string) string { p, _ := h.ev.Get(name); return p.Value }

// guests are the addresses on the row, in order.
func (h held) guests() []string {
	var out []string
	for _, p := range h.ev.Props() {
		if p.Name == "ATTENDEE" {
			out = append(out, strings.TrimPrefix(p.Value, "mailto:"))
		}
	}
	return out
}

func (a *inviteRig) held(t *testing.T) held {
	t.Helper()
	rows := a.proton(t, meetUID)
	if len(rows) != 1 {
		t.Fatalf("Proton holds %d rows of the meeting, want 1", len(rows))
	}
	return a.opened(t, rows[0])
}

// opened is row, one of the meeting's.
func (a *inviteRig) opened(t *testing.T, row events.Row) held {
	t.Helper()
	addr := a.f.AddressKeyRing()
	g := service.OpenGroup(cache.Group{UID: meetUID, Rows: []cache.StoredRow{{ID: row.ID, UID: meetUID, Raw: row.Raw}}},
		service.GroupKeys{Calendar: a.f.CalendarKeyRing(a.cal), Own: func(string) *crypto.KeyRing { return addr }})
	var parts [][]byte
	for _, p := range g.Rows[0].Event.Parts {
		parts = append(parts, p.Text)
	}
	ev, err := ical.MergeEvent(parts)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		SharedEventID string
		Attendees     []struct {
			Token  string
			Status int
		}
	}
	if err := json.Unmarshal(row.Raw, &f); err != nil {
		t.Fatal(err)
	}
	h := held{id: row.ID, shared: f.SharedEventID, ev: ev, statuses: map[string]int{}}
	byToken := map[string]string{}
	for _, email := range h.guests() {
		byToken[mail.AttendeeToken(meetUID, email)] = email
	}
	for _, at := range f.Attendees {
		h.statuses[byToken[at.Token]] = at.Status // "" for a status without a line
	}
	return h
}

// wantGuests: Proton holds the meeting with these guests, each with a status.
func (a *inviteRig) wantGuests(t *testing.T, guests ...string) held {
	t.Helper()
	h := a.held(t)
	if got := h.guests(); !slices.Equal(got, guests) || len(h.statuses) != len(guests) {
		t.Errorf("Proton holds the guests %v with the statuses %v, want %v", got, h.statuses, guests)
	}
	return h
}

// runs is the journal.
func (a *inviteRig) runs(t *testing.T) store.InviteLog {
	t.Helper()
	log, err := a.journal().Load()
	if err != nil {
		t.Fatal(err)
	}
	return log
}

// wantRun: the journal holds one run at step, to be tried again in 30 s.
func (a *inviteRig) wantRun(t *testing.T, step store.InviteStep) {
	t.Helper()
	log := a.runs(t)
	if len(log.Runs) != 1 || log.Runs[0].Step != step {
		t.Fatalf("the journal holds the runs %+v, want one at %s", log.Runs, step)
	}
	if got := log.Runs[0].NextTry.Sub(a.clk.Now()); got != 30*time.Second {
		t.Errorf("the next try is in %s, want 30s", got)
	}
}

// wantSettled: nothing of a run is left.
func (a *inviteRig) wantSettled(t *testing.T) {
	t.Helper()
	if log := a.runs(t); len(log.Runs) != 0 {
		t.Errorf("the journal still holds %+v", log.Runs)
	}
}

// untold are the guests the journal says were not told, "+" before one who was
// being added.
func (a *inviteRig) untold(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, n := range a.runs(t).NotTold {
		if n.CalendarID != a.cal || n.UID != meetUID || n.Title == "" || n.Since.IsZero() || n.Ends.IsZero() {
			t.Errorf("not told %+v lacks something", n)
		}
		email := n.Email
		if n.Added {
			email = "+" + email
		}
		out = append(out, email)
	}
	return out
}

// wantActivity: the activity is of these "kind guests", oldest first, each
// with its time and the meeting's title.
func (a *inviteRig) wantActivity(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, e := range a.answerLog(t).Activity {
		if e.At.IsZero() || !strings.HasPrefix(e.Title, "Planning") {
			t.Errorf("activity %+v lacks its time or title", e)
		}
		if failed := !strings.HasSuffix(string(e.Kind), "-sent") || e.Kind == store.ActivityInvitationNotSent; failed != (e.Detail != "") {
			t.Errorf("activity %+v: a detail is for what failed, and it needs one", e)
		}
		got = append(got, strings.TrimSpace(string(e.Kind)+" "+strings.Join(e.Guests, ",")))
	}
	if !slices.Equal(got, want) {
		t.Errorf("activity\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// wantQuietLog: the log names no guest and no title.
func (a *inviteRig) wantQuietLog(t *testing.T) {
	t.Helper()
	for _, l := range strings.Split(a.logs.String(), "\n") {
		if strings.Contains(l, "@") || strings.Contains(l, "%40") || strings.Contains(l, "Planning") {
			t.Errorf("the log holds content: %s", l)
		}
	}
}

type sendFunc = func(*http.Request, func() (*http.Response, error)) (*http.Response, error)

// Proton's answers to a send: refused is a 422, unsent an answer lost with the
// email, lost one lost after the email left.
var (
	refused sendFunc = func(req *http.Request, _ func() (*http.Response, error)) (*http.Response, error) {
		return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
	}
	unsent sendFunc = func(*http.Request, func() (*http.Response, error)) (*http.Response, error) { return nil, errReset }
	lost   sendFunc = func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if res, err := send(); err == nil {
			_ = res.Body.Close()
		}
		return nil, errReset
	}
)

// answersTo gives the nth email (from 0) Proton's answer nth[n].
func answersTo(nth map[int]sendFunc) sendFunc {
	var mu sync.Mutex
	n := -1
	return func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		n++
		fn := nth[n]
		mu.Unlock()
		if fn == nil {
			return send()
		}
		return fn(req, send)
	}
}

// failingSync answers the nth sync call (from 0) 500: before Proton applies it,
// or, applied, after.
func (a *inviteRig) failingSync(nth int, applied bool) func(*http.Request) (*http.Response, error) {
	var mu sync.Mutex
	n := -1
	return func(req *http.Request) (*http.Response, error) {
		if !a.isSync(req) {
			return nil, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if n++; n != nth {
			return nil, nil
		}
		if applied {
			res, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			_ = res.Body.Close()
			return nil, errReset
		}
		return protonSays(req, http.StatusInternalServerError, 0), nil
	}
}

// hourLater is body, a meeting of an hour, an hour later.
func hourLater(t *testing.T, body string) string {
	t.Helper()
	start, err := time.Parse("20060102T150405Z", line(body, "DTSTART"))
	if err != nil {
		t.Fatal(err)
	}
	from := start.Unix()
	body = string(edit(t, []byte(body), "DTEND:"+stamp(from+3600), "DTEND:"+stamp(from+7200)))
	return string(edit(t, []byte(body), "DTSTART:"+stamp(from), "DTSTART:"+stamp(from+3600)))
}

// A new meeting with a Proton guest and another: its row is made first, without
// them, then one email leaves to both, then they are written.
func TestInviteEndToEnd(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{seed: withDora})
	body := strings.Replace(newMeeting(dora, bob), "SUMMARY:", "SEQUENCE:4\r\nSUMMARY:", 1)
	name := caldavURL("", answerID, a.cal, "chosen.ics")
	wantAnswer(t, a.do(t.Context(), http.MethodPut, name, []byte(body), "If-None-Match", "*"), http.StatusCreated, "")

	if o := a.order(); !slices.Equal(o, []string{"sync", "send", "sync"}) {
		t.Errorf("writes %v, want the meeting, the email, then the guests", o)
	}
	calls := a.f.SyncCalls()
	created, guests := calls[0].Body.Events[0].Event, calls[1].Body.Events[0].Event
	if len(created.Attendees) != 0 || len(created.AttendeesEventContent) != 0 || len(created.AddedProtonAttendees) != 0 {
		t.Errorf("the meeting was made with guests: %+v", created)
	}
	// The fake checks that dora's packet opens to the event's key.
	if got := guests.AddedProtonAttendees; len(got) != 1 || got[0].Email != dora {
		t.Errorf("AddedProtonAttendees = %+v, want dora's alone", got)
	}
	h := a.wantGuests(t, dora, bob)
	if h.statuses[dora] != 0 || h.statuses[bob] != 0 {
		t.Errorf("statuses %v, want none answered", h.statuses)
	}
	if got := strings.Join(a.emails(), " "); got != "request:"+dora+","+bob {
		t.Fatalf("sent %s, want one invitation to both", got)
	}
	for _, email := range []string{dora, bob} {
		ics := a.f.SentMail()[0].Opened[email].ICS
		if got := line(ics, "X-PM-SHARED-EVENT-ID"); got != h.shared || got == "" {
			t.Errorf("%s: X-PM-SHARED-EVENT-ID %q, want the row's %q", email, got, h.shared)
		}
		if strings.Contains(unfold(ics), "X-PM-SESSION-KEY") {
			t.Errorf("%s was sent the event's key:\n%s", email, ics)
		}
		if got := line(ics, "SEQUENCE"); got != "4" || h.value("SEQUENCE") != got {
			t.Errorf("%s: SEQUENCE %q, stored %q; want 4 in both", email, got, h.value("SEQUENCE"))
		}
		for _, token := range []string{mail.AttendeeToken(meetUID, dora), mail.AttendeeToken(meetUID, bob)} {
			contains(t, "the email", []byte(unfold(ics)), "X-PM-TOKEN="+token)
		}
	}
	a.wantSettled(t)
	if log := a.runs(t); len(log.Sent) != 1 || log.Sent[0].Recipients != 2 || len(log.NotTold) != 0 {
		t.Errorf("the journal counts %+v and %+v not told, want one email to 2 and nobody", log.Sent, log.NotTold)
	}
	a.wantActivity(t, "invitation-sent "+dora+","+bob)
	a.wantQuietLog(t)
	// It is served at the name the client chose.
	contains(t, "the served meeting", []byte(unfold(a.do(t.Context(), http.MethodGet, name, nil).Body.String())), "mailto:"+dora)
}

// Design §8, a row or more each: what the client is answered, what the guests
// were sent, what Proton holds, and what is left to do and to say.
func TestInviteOutcomes(t *testing.T) {
	t.Parallel()
	retitled := func(t *testing.T, a *inviteRig) string { return titled(a.body(t)) }
	for _, tc := range []struct {
		name   string
		guests []string // of the stored meeting; none: a new one
		body   func(*testing.T, *inviteRig) string
		send   map[int]sendFunc
		sync   func(*inviteRig) func(*http.Request) (*http.Response, error)

		status int
		code   string
		order  []string
		emails []string // those that left
		step   store.InviteStep
		title  string   // Proton's, "" for no meeting
		guest  []string // Proton's
		untold []string
		log    []string
	}{
		{name: "every email left", guests: []string{bob, cat},
			body: func(t *testing.T, a *inviteRig) string {
				return adding(titled(dropping(t, a.body(t), bob)), sent(dora))
			},
			status: 204, order: []string{"send", "send", "send", "sync"}, emails: []string{"cancel:" + bob, "update:" + cat, "request:" + dora},
			title: "Planning v2", guest: []string{cat, dora},
			log: []string{"cancellation-sent " + bob, "update-sent " + cat, "invitation-sent " + dora}},
		{name: "a new meeting, the email refused", body: func(*testing.T, *inviteRig) string { return newMeeting(bob, dora) },
			send: map[int]sendFunc{0: refused}, status: 502, code: "invitation-not-sent", order: []string{"sync", "send", "sync"},
			log: []string{"invitation-not-sent " + bob + "," + dora}},
		{name: "the first of three refused", guests: []string{bob, cat},
			body: func(t *testing.T, a *inviteRig) string {
				return adding(titled(dropping(t, a.body(t), bob)), sent(dora))
			},
			send: map[int]sendFunc{0: refused}, status: 502, code: "invitation-not-sent", order: []string{"send"},
			title: "Planning", guest: []string{bob, cat}, log: []string{"invitation-not-sent " + bob}},
		{name: "the first's answer lost, unsent", guests: []string{bob, cat},
			body: func(t *testing.T, a *inviteRig) string { return adding(retitled(t, a), sent(dora)) },
			send: map[int]sendFunc{0: unsent}, status: 504, code: "invitation-outcome-unknown", order: []string{"send"},
			step: store.InviteStepSending, title: "Planning", guest: []string{bob, cat}, log: []string{"invitation-outcome-unknown " + bob + "," + cat}},
		{name: "a new meeting, the answer lost, unsent", body: func(*testing.T, *inviteRig) string { return newMeeting(bob) },
			send: map[int]sendFunc{0: unsent}, status: 504, code: "invitation-outcome-unknown", order: []string{"sync", "send"},
			step: store.InviteStepSending, title: "Planning", log: []string{"invitation-outcome-unknown " + bob}},
		{name: "the first's answer lost, sent", guests: []string{bob}, body: retitled,
			send: map[int]sendFunc{0: lost}, status: 204, order: []string{"send", "sync"}, emails: []string{"update:" + bob},
			title: "Planning v2", guest: []string{bob}, log: []string{"update-sent " + bob}},
		{name: "a later update refused", guests: []string{bob, cat},
			body: func(t *testing.T, a *inviteRig) string {
				return adding(titled(dropping(t, a.body(t), cat)), sent(dora))
			},
			send: map[int]sendFunc{1: refused}, status: 204, order: []string{"send", "send", "send", "sync"}, emails: []string{"cancel:" + cat, "request:" + dora},
			title: "Planning v2", guest: []string{bob, dora}, untold: []string{bob},
			log: []string{"cancellation-sent " + cat, "guests-not-told " + bob, "invitation-sent " + dora}},
		{name: "a later invitation refused", guests: []string{bob}, body: func(t *testing.T, a *inviteRig) string { return adding(retitled(t, a), sent(dora)) },
			send: map[int]sendFunc{1: refused}, status: 204, order: []string{"send", "send", "sync"}, emails: []string{"update:" + bob},
			title: "Planning v2", guest: []string{bob}, untold: []string{"+" + dora}, log: []string{"update-sent " + bob, "guests-not-told " + dora}},
		{name: "a later answer lost, unsent", guests: []string{bob}, body: func(t *testing.T, a *inviteRig) string { return adding(retitled(t, a), sent(dora)) },
			send: map[int]sendFunc{1: unsent}, status: 204, order: []string{"send", "send", "sync"}, emails: []string{"update:" + bob},
			step: store.InviteStepWritten, title: "Planning v2", guest: []string{bob, dora}, log: []string{"update-sent " + bob, "invitation-outcome-unknown " + dora}},
		{name: "every email left, the write fails", guests: []string{bob}, body: retitled,
			sync:   func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(0, false) },
			status: 204, order: []string{"send", "sync"}, emails: []string{"update:" + bob},
			step: store.InviteStepTold, title: "Planning", guest: []string{bob}, log: []string{"update-sent " + bob, "invitation-not-recorded"}},
		{name: "every email left, the write's answer lost", guests: []string{bob}, body: retitled,
			sync:   func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(0, true) },
			status: 204, order: []string{"send", "sync"}, emails: []string{"update:" + bob}, title: "Planning v2", guest: []string{bob}, log: []string{"update-sent " + bob}},
		{name: "a new meeting, its guests not written", body: func(*testing.T, *inviteRig) string { return newMeeting(bob) },
			sync:   func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(1, false) },
			status: 201, order: []string{"sync", "send", "sync"}, emails: []string{"request:" + bob},
			step: store.InviteStepTold, title: "Planning", log: []string{"invitation-sent " + bob, "invitation-not-recorded"}},
		{name: "a new meeting that is not made", body: func(*testing.T, *inviteRig) string { return newMeeting(bob) },
			sync:   func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(0, false) },
			status: 503, order: []string{"sync"}},
		{name: "a new meeting made, the answer lost", body: func(*testing.T, *inviteRig) string { return newMeeting(bob) },
			sync:   func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(0, true) },
			status: 201, order: []string{"sync", "send", "sync"}, emails: []string{"request:" + bob},
			title: "Planning", guest: []string{bob}, log: []string{"invitation-sent " + bob}},
		{name: "a new meeting whose email is refused, and which cannot be deleted", body: func(*testing.T, *inviteRig) string { return newMeeting(bob) },
			send: map[int]sendFunc{0: refused}, sync: func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(1, false) },
			status: 502, code: "invitation-not-sent", order: []string{"sync", "send", "sync"}, step: store.InviteStepSending, title: "Planning",
			log: []string{"invitation-not-sent " + bob}},
		{name: "a delete, the email refused", guests: []string{bob, cat}, send: map[int]sendFunc{0: refused},
			status: 502, code: "invitation-not-sent", order: []string{"send"}, title: "Planning", guest: []string{bob, cat}, log: []string{"invitation-not-sent " + bob + "," + cat}},
		{name: "a delete", guests: []string{bob, cat}, status: 204, order: []string{"send", "sync"}, emails: []string{"cancel:" + bob + "," + cat},
			log: []string{"cancellation-sent " + bob + "," + cat}},
		{name: "a delete that fails", guests: []string{bob}, sync: func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(0, false) },
			status: 204, order: []string{"send", "sync"}, emails: []string{"cancel:" + bob}, step: store.InviteStepTold, title: "Planning", guest: []string{bob},
			log: []string{"cancellation-sent " + bob, "invitation-not-recorded"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: tc.guests, seed: withDora})
			var rec *httptest.ResponseRecorder
			var on func(*http.Request) (*http.Response, error)
			if tc.sync != nil {
				on = tc.sync(a)
			}
			if tc.body == nil {
				a.hook(answersTo(tc.send), on)
				rec = a.remove(t)
			} else {
				body := tc.body(t, a)
				a.hook(answersTo(tc.send), on)
				rec = a.save(t, body)
			}
			wantAnswer(t, rec, tc.status, tc.code)
			if o := a.order(); !slices.Equal(o, tc.order) {
				t.Errorf("writes %v, want %v", o, tc.order)
			}
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want %v", got, tc.emails)
			}
			if tc.step == "" {
				a.wantSettled(t)
			} else {
				a.wantRun(t, tc.step)
			}
			if tc.title == "" {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want no meeting", len(rows))
				}
			} else if h := a.wantGuests(t, tc.guest...); h.value("SUMMARY") != tc.title {
				t.Errorf("Proton holds %q, want %q", h.value("SUMMARY"), tc.title)
			}
			if got := a.untold(t); !slices.Equal(got, tc.untold) {
				t.Errorf("not told %v, want %v", got, tc.untold)
			}
			a.wantActivity(t, tc.log...)
			a.wantQuietLog(t)
			// An invitation that did not leave gives its guest no key either.
			for _, c := range a.f.SyncCalls() {
				for _, e := range c.Body.Events {
					if e.Event != nil && !slices.Contains(tc.guest, dora) && len(e.Event.AddedProtonAttendees) != 0 {
						t.Errorf("AddedProtonAttendees = %+v for a guest who is not on the meeting", e.Event.AddedProtonAttendees)
					}
				}
			}
			if tc.step != "" { // until it is settled, any other save would be undone
				if rec := a.remove(t); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "30" {
					t.Errorf("another change = %d, Retry-After %q; want 503 and 30", rec.Code, rec.Header().Get("Retry-After"))
				}
			}
		})
	}
}

// crashing makes pcb die as it makes the nth request (from 0) that is names:
// before Proton gets it, or after it is done.
func (a *inviteRig) crashing(nth int, done bool, is func(*http.Request) bool) {
	var mu sync.Mutex
	n := -1
	die := func(req *http.Request, send func() (*http.Response, error)) {
		if !is(req) {
			return
		}
		mu.Lock()
		n++
		now := n == nth
		mu.Unlock()
		if !now {
			return
		}
		if done {
			if res, err := send(); err == nil {
				_ = res.Body.Close()
			}
		}
		panic("pcb dies")
	}
	a.hook(func(req *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		die(req, send)
		return send()
	}, func(req *http.Request) (*http.Response, error) {
		die(req, func() (*http.Response, error) { return http.DefaultTransport.RoundTrip(req) })
		return nil, nil
	})
}

func isDraft(req *http.Request) bool {
	return req.Method == http.MethodPost && req.URL.Path == "/mail/v4/messages"
}

func isAttachment(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/mail/v4/attachments")
}

// Wherever pcb dies, what the journal says by then is enough to go on: no email
// leaves twice, Proton is written if one left, and nothing is if none did: none
// leaves any more then, as the client was not told that its save succeeded.
func TestInviteTakenUpFromTheJournal(t *testing.T) {
	t.Parallel()
	create := func(*testing.T, *inviteRig) string { return newMeeting(bob, dora) }
	change := func(t *testing.T, a *inviteRig) string {
		body := adding(titled(hourLater(t, dropping(t, a.body(t), bob))), sent(dora))
		return adding(body, "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT20M", "DESCRIPTION:Reminder", "END:VALARM")
	}
	made, told := []string{"request:" + bob + "," + dora}, []string{"cancel:" + bob, "update:" + cat, "request:" + dora}
	for _, tc := range []struct {
		name string
		body func(*testing.T, *inviteRig) string
		nth  int
		done bool
		is   func(*inviteRig, *http.Request) bool

		step   store.InviteStep // the journal's by then
		emails []string         // in the end; none: nothing left
	}{
		{"before the create", create, 0, false, (*inviteRig).syncs, store.InviteStepPrepared, nil},
		{"the create done", create, 0, true, (*inviteRig).syncs, store.InviteStepPrepared, nil},
		{"before the draft of a new meeting", create, 0, false, drafts, store.InviteStepSending, nil},
		{"the draft made", create, 0, true, drafts, store.InviteStepSending, nil},
		{"before the ICS is attached", create, 0, false, attaches, store.InviteStepSending, nil},
		{"the first email gone", create, 0, true, sends, store.InviteStepSending, made},
		{"before the write of the guests", create, 1, false, (*inviteRig).syncs, store.InviteStepTold, made},
		{"the guests written", create, 1, true, (*inviteRig).syncs, store.InviteStepTold, made},
		{"a change, the first email gone", change, 0, true, sends, store.InviteStepSending, told},
		{"a change, before the second draft", change, 1, false, drafts, store.InviteStepSending, told},
		{"a change, the second email gone", change, 1, true, sends, store.InviteStepSending, told},
		{"a change, before the write", change, 0, false, (*inviteRig).syncs, store.InviteStepTold, told},
		{"a change written", change, 0, true, (*inviteRig).syncs, store.InviteStepTold, told},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := inviteOptions{seed: withDora}
			if tc.emails == nil || len(tc.emails) == 1 {
				o.guests = nil
			} else {
				o.guests = []string{bob, cat}
			}
			a := newInviteRig(t, o)
			body := tc.body(t, a)
			a.crashing(tc.nth, tc.done, func(req *http.Request) bool { return tc.is(a, req) })
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("pcb did not die")
					}
				}()
				a.save(t, body)
			}()
			a.hook(nil, nil)
			if log := a.runs(t); len(log.Runs) != 1 || log.Runs[0].Step != tc.step {
				t.Fatalf("the journal holds %+v, want one run at %s", log.Runs, tc.step)
			}
			err := a.svc.ResumeInvite(t.Context(), a.cal, meetUID)
			if (err != nil) != (tc.emails == nil) {
				t.Errorf("taken up: %v", err)
			}
			a.wantSettled(t)
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want %v", got, tc.emails)
			}
			if tc.emails == nil {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want no meeting", len(rows))
				}
				return
			}
			if len(tc.emails) == 1 {
				a.wantGuests(t, bob, dora)
			} else {
				h := a.wantGuests(t, cat, dora)
				if h.value("SUMMARY") != "Planning v2" || h.value("DTSTART") != stamp(base+3600) || h.value("SEQUENCE") != "1" {
					t.Errorf("Proton holds %q at %s, SEQUENCE %s; want the change", h.value("SUMMARY"), h.value("DTSTART"), h.value("SEQUENCE"))
				}
				contains(t, "the served meeting", a.get(t), "TRIGGER:-PT20M")
			}
			last := a.f.SyncCalls()
			packets := last[len(last)-1].Body.Events[0].Event
			if packets == nil || len(packets.AddedProtonAttendees) != 1 || packets.AddedProtonAttendees[0].Email != dora {
				t.Errorf("the last write's AddedProtonAttendees are %+v, want dora's", packets)
			}
		})
	}
}

func (a *inviteRig) syncs(req *http.Request) bool   { return a.isSync(req) }
func drafts(_ *inviteRig, req *http.Request) bool   { return isDraft(req) }
func attaches(_ *inviteRig, req *http.Request) bool { return isAttachment(req) }
func sends(_ *inviteRig, req *http.Request) bool    { return isSend(req) }

// A client that gives up during the emails, and saves the same body again, is
// told it is saved: the first save went on without it, and nobody is emailed
// twice. Its ETag, or its If-None-Match, is by then of before.
func TestInviteRepeatedPutSendsOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		guests []string
		body   func(*testing.T, *inviteRig) string
		emails []string
	}{
		{"a new meeting", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, []string{"request:" + bob}},
		{"a change", []string{bob, cat}, func(t *testing.T, a *inviteRig) string {
			return adding(hourLater(t, dropping(t, a.body(t), cat)), sent(dan))
		}, []string{"cancel:" + cat, "update:" + bob, "request:" + dan}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: tc.guests})
			body, hdr := tc.body(t, a), []string{"If-None-Match", "*"}
			if tc.guests != nil {
				hdr = []string{"If-Match", a.do(t.Context(), http.MethodGet, a.url(), nil).Header().Get("ETag")}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			meanwhile := make(chan *httptest.ResponseRecorder, 1)
			var once sync.Once
			a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				once.Do(func() {
					cancel()
					go func() { meanwhile <- a.save(t, body, hdr...) }()
				})
				return send()
			}, nil)
			a.do(ctx, http.MethodPut, a.url(), []byte(body), hdr...)
			var again *httptest.ResponseRecorder
			select {
			case again = <-meanwhile:
			case <-time.After(waitLimit):
				t.Fatal("the save made meanwhile did not end")
			}
			wantAnswer(t, again, http.StatusNoContent, "")
			wantAnswer(t, a.save(t, body, hdr...), http.StatusNoContent, "")
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want once %v", got, tc.emails)
			}
			a.wantSettled(t)
			// Only the very same save may ignore its precondition.
			wantAnswer(t, a.save(t, titled(body), hdr...), http.StatusPreconditionFailed, "")
		})
	}
}

// The same save made again before the first has sent anything, while it asks
// Proton about the guests, was planned on the meeting as it was: when its turn
// comes Proton holds what it asks for, and it is told so.
func TestInviteRepeatedDuringTheLookups(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		guests []string
		body   func(*testing.T, *inviteRig) string
		first  int
		emails []string
	}{
		{"a new meeting", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, http.StatusCreated, []string{"request:" + bob}},
		{"a move", []string{bob}, func(t *testing.T, a *inviteRig) string { return hourLater(t, a.body(t)) }, http.StatusNoContent, []string{"update:" + bob}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: tc.guests})
			body, hdr := tc.body(t, a), []string{"If-None-Match", "*"}
			if tc.guests != nil {
				hdr = []string{"If-Match", a.do(t.Context(), http.MethodGet, a.url(), nil).Header().Get("ETag")}
			}
			asking, refreshed, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once, onceRefresh sync.Once
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if isLookup(req) {
					once.Do(func() { close(asking); <-release })
				}
				select {
				case <-asking:
					if a.isReadBack(req) {
						onceRefresh.Do(func() { close(refreshed) })
					}
				default:
				}
				return nil, nil
			})
			var wg sync.WaitGroup
			var one, two *httptest.ResponseRecorder
			wg.Go(func() { one = a.save(t, body, hdr...) })
			await(t, asking, "the first save's lookups")
			wg.Go(func() { two = a.save(t, body, hdr...) })
			await(t, refreshed, "the second save's refresh")
			unlock, err := a.svc.LockCalendar(t.Context(), a.cal) // free once the second is planned
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			close(release)
			wg.Wait()
			wantAnswer(t, one, tc.first, "")
			wantAnswer(t, two, http.StatusNoContent, "")
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want once %v", got, tc.emails)
			}
			a.wantGuests(t, bob)
			a.wantSettled(t)
		})
	}
}

// A save that names a guest under two spellings, one of them stored, is known
// as a repeat once Proton has said that they are one address. A stale save that
// asks for something else stays a conflict, and so does one that adds somebody.
func TestInviteRepeatedUnderTwoSpellings(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{})
	body, hdr := newMeeting(dotted, "eved@gmail.com"), []string{"If-None-Match", "*"}
	wantAnswer(t, a.save(t, body, hdr...), http.StatusCreated, "")
	emails, writes := a.emails(), a.order()
	if !slices.Equal(emails, []string{"request:" + dotted}) {
		t.Fatalf("sent %v, want one invitation", emails)
	}
	before := a.lookups()
	wantAnswer(t, a.save(t, body, hdr...), http.StatusNoContent, "")
	if got := a.lookups(); got != [3]int{before[0] + 1, before[1], before[2]} {
		t.Errorf("canonical, keys and settings calls went from %v to %v, want one canonical call more", before, got)
	}
	wantAnswer(t, a.save(t, titled(body), hdr...), http.StatusPreconditionFailed, "")
	wantAnswer(t, a.save(t, adding(body, sent(bob)), hdr...), http.StatusPreconditionFailed, "")
	a.hook(nil, failing(http.StatusInternalServerError, isCanonical))
	wantAnswer(t, a.save(t, body, hdr...), http.StatusServiceUnavailable, "")
	if got := a.emails(); !slices.Equal(got, emails) {
		t.Errorf("sent %v, want nobody told again", got)
	}
	if got := a.order(); !slices.Equal(got, writes) {
		t.Errorf("writes %v, want no more than %v", got, writes)
	}
	a.wantGuests(t, dotted)
	a.wantSettled(t)
}

// A meeting moved three times: each email says the version Proton then holds,
// the last one the time it is at.
func TestInviteSuccessiveMoves(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	for i := range 3 {
		wantAnswer(t, a.save(t, hourLater(t, a.body(t))), http.StatusNoContent, "")
		mails := a.f.SentMail()
		if len(mails) != i+1 {
			t.Fatalf("%d emails after %d moves", len(mails), i+1)
		}
		ics, h := mails[i].Opened[bob].ICS, a.held(t)
		want, at := string(rune('1'+i)), stamp(base+int64(i+1)*3600)
		if line(ics, "SEQUENCE") != want || h.value("SEQUENCE") != want {
			t.Errorf("move %s: SEQUENCE %q emailed, %q stored", want, line(ics, "SEQUENCE"), h.value("SEQUENCE"))
		}
		if line(ics, "DTSTART") != at || h.value("DTSTART") != at {
			t.Errorf("move %s: DTSTART %q emailed, %q stored; want %s", want, line(ics, "DTSTART"), h.value("DTSTART"), at)
		}
	}
	a.wantSettled(t)
}

// missed is a meeting with bob, moved by an hour without his being told: the
// email to cat, removed, left before his was refused.
func missed(t *testing.T) *inviteRig {
	t.Helper()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
	a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
	wantAnswer(t, a.save(t, hourLater(t, dropping(t, a.body(t), cat))), http.StatusNoContent, "")
	a.hook(nil, nil)
	if got := a.untold(t); !slices.Equal(got, []string{bob}) {
		t.Fatalf("precondition: not told %v, want bob", got)
	}
	return a
}

// A guest an email did not reach is told by the next one, of the meeting as it
// is by then; and is forgotten once off the meeting, or the meeting gone.
func TestInviteNotToldIsToldNext(t *testing.T) {
	t.Parallel()
	const status = "SCHEDULE-STATUS=5.1"
	for _, tc := range []struct {
		name string
		do   func(*testing.T, *inviteRig)
		mail string // the one email more, "" for none
	}{
		{"a later title", func(t *testing.T, a *inviteRig) {
			wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
			ics := last(a.f.SentMail()).Opened[bob].ICS
			if line(ics, "DTSTART") != stamp(base+3600) || line(ics, "SUMMARY") != "Planning v2" || line(ics, "SEQUENCE") != a.held(t).value("SEQUENCE") {
				t.Errorf("bob is sent\n%s\nwant the meeting as it is now", ics)
			}
		}, "update:" + bob},
		{"removed", func(t *testing.T, a *inviteRig) {
			wantAnswer(t, a.save(t, dropping(t, a.body(t), bob)), http.StatusNoContent, "")
		}, "cancel:" + bob},
		{"removed, whom Proton cannot reach any more", func(t *testing.T, a *inviteRig) {
			a.f.SetUnreachable(bob)
			wantAnswer(t, a.save(t, dropping(t, a.body(t), bob)), http.StatusNoContent, "")
		}, ""},
		{"the meeting deleted", func(t *testing.T, a *inviteRig) { wantAnswer(t, a.remove(t), http.StatusNoContent, "") }, "cancel:" + bob},
		{"the meeting deleted, bob out of reach", func(t *testing.T, a *inviteRig) {
			a.f.SetUnreachable(bob)
			wantAnswer(t, a.remove(t), http.StatusNoContent, "")
		}, ""},
		{"the meeting over", func(t *testing.T, a *inviteRig) {
			a.clk.advance(time.Unix(base, 0).Add(48 * time.Hour).Sub(a.clk.Now()))
			if body := a.body(t); strings.Contains(body, status) {
				t.Errorf("bob is still served as not told:\n%s", body)
			}
			a.record(t, func(*store.InviteLog) {}) // any later save of the account's
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := missed(t)
			contains(t, "the served meeting", []byte(a.body(t)), status)
			before := len(a.emails())
			tc.do(t, a)
			if got := strings.Join(a.emails()[before:], " "); got != tc.mail {
				t.Errorf("sent %q more, want %q", got, tc.mail)
			}
			if got := a.untold(t); len(got) != 0 {
				t.Errorf("still not told: %v", got)
			}
			if rec := a.do(t.Context(), http.MethodGet, a.url(), nil); strings.Contains(rec.Body.String(), "SCHEDULE-STATUS") {
				t.Errorf("the meeting still shows a guest not told:\n%s", rec.Body)
			}
		})
	}
	t.Run("a change nobody is told of", func(t *testing.T) {
		t.Parallel()
		a := missed(t)
		before := len(a.emails())
		wantAnswer(t, a.save(t, adding(a.body(t), "TRANSP:TRANSPARENT")), http.StatusNoContent, "")
		if got := a.untold(t); !slices.Equal(got, []string{bob}) || len(a.emails()) != before {
			t.Errorf("not told %v, %d emails more; want bob still, and none", got, len(a.emails())-before)
		}
	})
}

// A guest who stays and was not told is served with SCHEDULE-STATUS=5.1, on
// the account's own URLs with the switch on; it changes the ETag, and what an
// app sends back of it is neither stored nor a change. One who could not be
// invited is not on the meeting, and shows nothing.
func TestNotToldGuestIsServed(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
	wantAnswer(t, a.save(t, a.body(t)), http.StatusNoContent, "") // written as pcb writes it
	read := func(url string) (string, string) {
		rec := a.do(t.Context(), http.MethodGet, url, nil)
		return unfold(rec.Body.String()), rec.Header().Get("ETag")
	}
	compat := strings.Replace(a.url(), "/dav/"+answerID+"/", "/dav/", 1)
	plain, e0 := read(a.url())
	_, c0 := read(compat)
	untold := store.NotTold{CalendarID: a.cal, UID: meetUID, Title: "Planning", Email: bob, Since: a.clk.Now()}
	invited := untold
	invited.Email, invited.Added = dan, true
	a.record(t, func(l *store.InviteLog) { l.NotTold = []store.NotTold{invited} })
	if body, etag := read(a.url()); body != plain || etag != e0 {
		t.Errorf("a guest who could not be invited changes what is served (ETag %s, was %s):\n%s", etag, e0, body)
	}
	a.record(t, func(l *store.InviteLog) { l.NotTold = []store.NotTold{untold, invited} })
	body, e1 := read(a.url())
	if e1 == e0 {
		t.Error("the ETag does not say that bob was not told")
	}
	for _, l := range strings.Split(body, "\r\n") {
		if strings.HasPrefix(l, "ATTENDEE") && strings.Contains(l, "SCHEDULE-STATUS=5.1") != strings.HasSuffix(l, "mailto:"+bob) {
			t.Errorf("served %s; want bob's status alone", l)
		}
	}
	if got, etag := read(compat); strings.Contains(got, "SCHEDULE-STATUS") || etag != c0 {
		t.Errorf("the compatibility URL's ETag is %s, was %s, and it serves\n%s", etag, c0, got)
	}

	writes := len(a.order())
	wantAnswer(t, a.save(t, body, "If-Match", e1), http.StatusNoContent, "")
	if n := len(a.order()); n != writes {
		t.Errorf("the body sent back as served made %d writes, want none", n-writes)
	}
	wantAnswer(t, a.save(t, adding(body, "TRANSP:TRANSPARENT"), "If-Match", e1), http.StatusNoContent, "")
	if h := a.held(t); h.value("TRANSP") != "TRANSPARENT" || strings.Contains(string(h.ev.Bytes()), "SCHEDULE-STATUS") {
		t.Errorf("Proton holds\n%s\nwant the change, without the status", h.ev.Bytes())
	}
	setInvites(t, a.env, true, false)
	if got, _ := read(a.url()); strings.Contains(got, "SCHEDULE-STATUS") {
		t.Errorf("served with the switch off:\n%s", got)
	}
}

// answers records a guest's answer in Proton.
func (a *inviteRig) answers(t *testing.T, email string, status int) {
	t.Helper()
	a.clk.advance(time.Second)
	row := a.proton(t, meetUID)[0]
	var f struct{ Attendees []struct{ ID, Token string } }
	if err := json.Unmarshal(row.Raw, &f); err != nil {
		t.Fatal(err)
	}
	for _, at := range f.Attendees {
		if at.Token == mail.AttendeeToken(meetUID, email) {
			if err := events.PutAttendeeStatus(t.Context(), a.pc, a.cal, row.ID, at.ID, status, a.clk.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("%s is not on the meeting", email)
}

// The write of a move fails, a guest accepts the new time meanwhile: the write
// made later keeps it, and resets the answers to the time before.
func TestInviteLaterWriteKeepsANewAnswer(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
	a.answers(t, bob, 1)
	a.answers(t, cat, 3)
	a.hook(nil, a.failingSync(0, false))
	wantAnswer(t, a.save(t, hourLater(t, a.body(t))), http.StatusNoContent, "")
	a.hook(nil, nil)
	a.wantRun(t, store.InviteStepTold)
	a.answers(t, bob, 3)
	if err := a.svc.ResumeInvite(t.Context(), a.cal, meetUID); err != nil {
		t.Fatal(err)
	}
	h := a.wantGuests(t, bob, cat)
	if h.value("DTSTART") != stamp(base+3600) || h.statuses[bob] != 3 || h.statuses[cat] != 0 {
		t.Errorf("at %s with the answers %v; want the new time, bob's answer to it, and cat's to the old one gone", h.value("DTSTART"), h.statuses)
	}
	a.wantSettled(t)
	if got := a.emails(); len(got) != 1 {
		t.Errorf("sent %v, want the one email", got)
	}
}

// An email whose outcome was not known is read back later, never sent again,
// and what §8 says of that outcome is done then.
func TestInviteOutcomeKnownLater(t *testing.T) {
	t.Parallel()
	const grace = mail.SendGrace + time.Second
	withDan := func(t *testing.T, a *inviteRig) string { return adding(titled(a.body(t)), sent(dan)) }
	// cutBack cuts the read back of a draft: Proton does not say.
	cutBack := func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/mail/v4/messages/") {
			return nil, errReset
		}
		return nil, nil
	}
	for _, tc := range []struct {
		name   string
		guests []string
		body   func(*testing.T, *inviteRig) string
		send   map[int]sendFunc
		status int
		code   string // of the taken up run, "" for success
		emails []string
		title  string
		guest  []string
		untold []string
		log    []string // after the first entries
	}{
		{"the first of a change left", []string{bob}, withDan, map[int]sendFunc{0: lost}, 504, "",
			[]string{"update:" + bob, "request:" + dan}, "Planning v2", []string{bob, dan}, nil,
			[]string{"invitation-outcome-unknown " + bob, "update-sent " + bob, "invitation-sent " + dan}},
		{"the first of a change did not", []string{bob}, withDan, map[int]sendFunc{0: unsent}, 504, service.RefuseInvitationNotSent,
			nil, "Planning", []string{bob}, nil,
			[]string{"invitation-outcome-unknown " + bob, "invitation-not-sent " + bob}},
		{"a new meeting's left", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, map[int]sendFunc{0: lost}, 504, "",
			[]string{"request:" + bob}, "Planning", []string{bob}, nil,
			[]string{"invitation-outcome-unknown " + bob, "invitation-sent " + bob}},
		{"a new meeting's did not", nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) }, map[int]sendFunc{0: unsent}, 504, service.RefuseInvitationNotSent,
			nil, "", nil, nil, []string{"invitation-outcome-unknown " + bob, "invitation-not-sent " + bob}},
		{"a later one left", []string{bob}, withDan, map[int]sendFunc{1: lost}, 204, "",
			[]string{"update:" + bob, "request:" + dan}, "Planning v2", []string{bob, dan}, nil,
			[]string{"update-sent " + bob, "invitation-outcome-unknown " + dan, "invitation-sent " + dan}},
		{"a later invitation did not", []string{bob}, withDan, map[int]sendFunc{1: unsent}, 204, "",
			[]string{"update:" + bob}, "Planning v2", []string{bob}, []string{"+" + dan},
			[]string{"update-sent " + bob, "invitation-outcome-unknown " + dan, "guests-not-told " + dan}},
		{"a later update did not", []string{bob, cat}, func(t *testing.T, a *inviteRig) string { return titled(dropping(t, a.body(t), cat)) },
			map[int]sendFunc{1: unsent}, 204, "", []string{"cancel:" + cat}, "Planning v2", []string{bob}, []string{bob},
			[]string{"cancellation-sent " + cat, "invitation-outcome-unknown " + bob, "guests-not-told " + bob}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: tc.guests})
			body := tc.body(t, a)
			a.hook(answersTo(tc.send), cutBack)
			if rec := a.save(t, body); rec.Code != tc.status {
				t.Fatalf("answered %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			a.hook(nil, cutBack)
			sends := len(a.f.SentMail())
			_ = a.svc.ResumeInvite(t.Context(), a.cal, meetUID) // Proton does not say yet
			if n := len(a.f.SentMail()); n != sends || len(a.runs(t).Runs) != 1 {
				t.Fatalf("%d emails more and %d runs while the outcome is unknown, want none and the run", n-sends, len(a.runs(t).Runs))
			}
			a.hook(nil, nil)
			a.clk.advance(grace)
			err := a.svc.ResumeInvite(t.Context(), a.cal, meetUID)
			if tc.code != "" {
				wantRefusalCode(t, err, tc.code)
			} else if err != nil {
				t.Errorf("taken up: %v", err)
			}
			a.wantSettled(t)
			if got := a.emails(); !slices.Equal(got, tc.emails) {
				t.Errorf("sent %v, want %v", got, tc.emails)
			}
			if tc.title == "" {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want no meeting", len(rows))
				}
			} else if h := a.wantGuests(t, tc.guest...); h.value("SUMMARY") != tc.title {
				t.Errorf("Proton holds %q, want %q", h.value("SUMMARY"), tc.title)
			}
			if got := a.untold(t); !slices.Equal(got, tc.untold) {
				t.Errorf("not told %v, want %v", got, tc.untold)
			}
			a.wantActivity(t, tc.log...)
			a.wantQuietLog(t)
		})
	}
}

// The create of a new meeting is made at Proton, and neither its answer nor its
// read back arrives: nobody is emailed, the client saves again, and the row is
// deleted, at once or, when Proton still does not answer, when the run is taken
// up. With a row the web app made meanwhile, the meeting is no longer the run's:
// all of it stays.
func TestInviteLostCreateIsUndone(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lost int // reads that fail once the create was made; pcb tries each 3 times
		kept bool
	}{"one read back is lost": {3, false}, "Proton answers no more": {1 << 30, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{})
			create := a.failingSync(0, true)
			var mu sync.Mutex
			made, failed := false, 0
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				if a.isSync(req) {
					made = true
				}
				if a.isReadBack(req) && made && failed < tc.lost {
					failed++
					return nil, errReset
				}
				return create(req)
			})
			if rec := a.save(t, newMeeting(bob)); rec.Code < 500 {
				t.Errorf("answered %d %s, want a failure", rec.Code, rec.Body)
			}
			a.hook(nil, nil)
			if failed == 0 {
				t.Fatal("no read back was lost")
			}
			if tc.kept {
				a.wantRun(t, store.InviteStepPrepared)
				if rows := a.proton(t, meetUID); len(rows) != 1 {
					t.Fatalf("precondition: Proton holds %d rows, want the lost create's", len(rows))
				}
				theirs := a.f.AddEvent(a.cal, meeting(base, cat))
				if err := a.svc.ResumeInvite(t.Context(), a.cal, meetUID); err == nil {
					t.Error("taken up: no error, want the save not sent")
				}
				if rows := a.proton(t, meetUID); len(rows) != 2 || !slices.ContainsFunc(rows, func(r events.Row) bool { return r.ID == theirs }) {
					t.Errorf("Proton holds %d rows, want the web app's and the run's", len(rows))
				}
				if got := a.lastDetail(t); !strings.Contains(got, "kept without its guests") {
					t.Errorf("the activity says %q, want that the meeting was kept", got)
				}
			} else if rows := a.proton(t, meetUID); len(rows) != 0 {
				t.Errorf("Proton holds %d rows, want none", len(rows))
			}
			a.wantSettled(t)
			if got := a.emails(); len(got) != 0 {
				t.Errorf("sent %v, want nothing", got)
			}
		})
	}
}

// The meeting is deleted in Proton once its guests were told of a change: it is
// not made again, and the activity says so.
func TestInviteMeetingGoneBeforeTheWrite(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	body := titled(a.body(t))
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		a.f.DeleteEvent(a.cal, a.proton(t, meetUID)[0].ID)
		return send()
	}, nil)
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	if o := a.order(); !slices.Equal(o, []string{"send"}) {
		t.Errorf("writes %v, want the email alone", o)
	}
	a.wantSettled(t)
	a.wantActivity(t, "update-sent "+bob, "invitation-not-recorded")
}

// A meeting whose guests' lines pcb cannot prove to be the account's is deleted
// without an email, and the activity and the log say so.
func TestInviteDeleteOfAnUnprovenMeetingIsSaid(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{seed: func(f *protontest.Fake, cal string) {
		e := meeting(base, bob)
		e.Unsigned = protontest.AttendeesPart
		f.AddEvent(cal, e)
	}})
	wantAnswer(t, a.remove(t), http.StatusNoContent, "")
	if rows := a.proton(t, meetUID); len(rows) != 0 {
		t.Errorf("Proton still holds %d rows", len(rows))
	}
	a.wantNobodyTold(t)
	a.wantActivity(t, "guests-not-told")
	contains(t, "the log", []byte(a.logs.String()), "a meeting was deleted without telling its guests")
	a.wantQuietLog(t)
}

// A meeting whose email pcb cannot write, for a time zone it does not know, can
// be deleted: its guests are not told, and the activity names them. A change of
// it stays refused.
func TestInviteUnwritableEmail(t *testing.T) {
	t.Parallel()
	rig := func(t *testing.T) *inviteRig {
		return newInviteRig(t, inviteOptions{seed: func(f *protontest.Fake, cal string) {
			e := meeting(base, bob, cat)
			for _, name := range []string{"DTSTART", "DTEND"} {
				e.Card = strings.Replace(e.Card, name+":", name+";TZID=Mars/Olympus:", 1)
			}
			e.Card = strings.ReplaceAll(e.Card, "00Z\r\nDTEND", "00\r\nDTEND")
			e.Card = strings.ReplaceAll(e.Card, "00Z\r\nSUMMARY", "00\r\nSUMMARY")
			f.AddEvent(cal, e)
		}})
	}
	t.Run("a delete", func(t *testing.T) {
		t.Parallel()
		a := rig(t)
		wantAnswer(t, a.remove(t), http.StatusNoContent, "")
		if rows := a.proton(t, meetUID); len(rows) != 0 {
			t.Errorf("Proton still holds %d rows", len(rows))
		}
		a.wantNobodyTold(t)
		a.wantActivity(t, "guests-not-told "+bob+","+cat)
		contains(t, "the activity", []byte(a.lastDetail(t)), "deleted without an email")
		contains(t, "the log", []byte(a.logs.String()), "a meeting was deleted without telling its guests")
		a.wantQuietLog(t)
	})
	t.Run("a change", func(t *testing.T) {
		t.Parallel()
		a := rig(t)
		wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusForbidden, "unknown-tzid")
		if h := a.wantGuests(t, bob, cat); h.value("SUMMARY") != "Planning" {
			t.Errorf("Proton holds %q, want the meeting as it was", h.value("SUMMARY"))
		}
		a.wantNothing(t)
		a.wantActivity(t)
	})
}

func last[T any](list []T) T { return list[len(list)-1] }
