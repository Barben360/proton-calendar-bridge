package service_test

// Saving a meeting the account organises, over CalDAV on the account's own
// URL with the invites switch on, up to the first email: what is refused, and
// that a refusal leaves nothing behind (no email, no draft, no write, no
// journal). What becomes of a save that passes every check is in
// inviterun_test.go.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/caldav"
	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// The meeting and its guests. The UID has no "@", so that any in the log is
// an address.
const (
	meetUID = "meeting-1"
	bob     = "bob@example.org"
	cat     = "cat@example.org"
	dan     = "dan@example.org"
	dotted  = "eve.d@gmail.com" // whose canonical form is eved@gmail.com
)

// stored is email's ATTENDEE line as pcb stores it, folded.
func stored(email string) string {
	canonical := strings.Replace(email, "eve.d@", "eved@", 1)
	return "ATTENDEE;CN=" + email + ";RSVP=TRUE\r\n ;X-PM-TOKEN=" + mail.AttendeeToken(meetUID, canonical) + "\r\n :mailto:" + email
}

// sent is email's ATTENDEE line as a calendar app adds it.
func sent(email string, params ...string) string {
	return "ATTENDEE;" + strings.Join(append(params, "PARTSTAT=NEEDS-ACTION"), ";") + ":mailto:" + email
}

type inviteOptions struct {
	protontest.Options
	guests []string // of the stored meeting; none: no meeting is stored
	start  int64    // of the stored meeting; 0: base
	seed   func(f *protontest.Fake, cal string)
}

// inviteRig is an answerRig on the meeting, with the invites switch on.
type inviteRig struct {
	*answerRig
	told    [][]string // the emails of each save that passed every check
	skipped [][]string
	log     store.InviteLog // as the test left it
}

func meeting(start int64, guests ...string) protontest.Event {
	extra := []string{"SEQUENCE:0", "ORGANIZER;CN=Me:mailto:" + answerMe}
	for _, g := range guests {
		extra = append(extra, stored(g))
	}
	return protontest.Event{UID: meetUID, Start: start, End: start + 3600, Color: green, Notifications: []protontest.Notification{}, Card: card(meetUID, "Planning", start, extra...)}
}

func newInviteRig(t *testing.T, o inviteOptions) *inviteRig {
	t.Helper()
	r := newRig(t, o.Options, func(f *protontest.Fake, cal string) {
		if len(o.guests) > 0 {
			start := o.start
			if start == 0 {
				start = base
			}
			f.AddEvent(cal, meeting(start, o.guests...))
		}
		if o.seed != nil {
			o.seed(f, cal)
		}
	})
	r.svc.UnpacedCalls()
	a := &inviteRig{answerRig: startAnswerRig(t, r)}
	a.uid = meetUID
	a.svc.OnTell(func(emails, skipped []string, recipients map[string]mail.Recipient) {
		a.told, a.skipped = append(a.told, emails), append(a.skipped, skipped)
		for _, e := range emails {
			_, to, _ := strings.Cut(e, ":")
			for _, email := range strings.Split(to, ",") {
				if recipients[strings.ToLower(email)].Scheme == 0 {
					t.Errorf("%s is about to be emailed, and how is not known", email)
				}
			}
		}
		// The run starts here: the account's turn and the calendar's lock are
		// held.
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := a.svc.HoldAnswers(ended); err == nil {
			t.Error("the account's sending turn is free when the emails are about to leave")
		}
		if _, err := a.svc.LockCalendar(ended, a.cal); err == nil {
			t.Error("the calendar's lock is free when the emails are about to leave")
		}
	})
	setInvites(t, a.env, true, true)
	return a
}

func (a *inviteRig) journal() *store.Invites {
	i := store.NewInvites(a.dirs.State, &seal.KeyFile{Path: a.cfg.Secrets.KeyFile})
	i.Now = a.clk.Now
	return i
}

// record changes the journal; wantNothing expects it as left here.
func (a *inviteRig) record(t *testing.T, fn func(*store.InviteLog)) {
	t.Helper()
	if err := a.journal().Update(t.Context(), func(l *store.InviteLog) error { fn(l); return nil }); err != nil {
		t.Fatal(err)
	}
	var err error
	if a.log, err = a.journal().Load(); err != nil {
		t.Fatal(err)
	}
}

// counted records emails sent at at, each to n recipients.
func (a *inviteRig) counted(t *testing.T, emails, n int, at time.Time) {
	t.Helper()
	a.record(t, func(l *store.InviteLog) {
		for range emails {
			l.Sent = append(l.Sent, store.SentCount{At: at, Recipients: n})
		}
	})
}

// body is the meeting as served, one line per property.
func (a *inviteRig) body(t *testing.T) string {
	t.Helper()
	return unfold(string(a.get(t)))
}

func adding(body string, lines ...string) string {
	return strings.Replace(body, "SUMMARY:", strings.Join(lines, "\r\n")+"\r\nSUMMARY:", 1)
}

func titled(body string) string {
	return strings.Replace(body, "SUMMARY:Planning", "SUMMARY:Planning v2", 1)
}

// dropping is body without email's ATTENDEE line.
func dropping(t *testing.T, body, email string) string {
	t.Helper()
	lines := strings.Split(body, "\r\n")
	out := slices.DeleteFunc(slices.Clone(lines), func(l string) bool {
		return strings.HasPrefix(l, "ATTENDEE") && strings.HasSuffix(l, "mailto:"+email)
	})
	if len(out) != len(lines)-1 {
		t.Fatalf("%s is not a guest of:\n%s", email, body)
	}
	return strings.Join(out, "\r\n")
}

// newMeeting is a calendar app's new meeting.
func newMeeting(guests ...string) string {
	lines := []string{"ORGANIZER:mailto:" + answerMe}
	for _, g := range guests {
		lines = append(lines, sent(g))
	}
	return adding(string(newEvent(meetUID, "Planning")), lines...)
}

// crowd is n guests.
func crowd(n int) []string {
	var out []string
	for i := range n {
		out = append(out, "g"+strconv.Itoa(i)+"@example.org")
	}
	return out
}

// keyless makes Proton hold email as an address of its own without a key.
func keyless(email string) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		if !isLookup(req) || req.URL.Query().Get("Email") != email {
			return nil, nil
		}
		res := protonSays(req, http.StatusOK, 1000)
		res.Body = io.NopCloser(strings.NewReader(`{"Code":1000,"RecipientType":1,"Keys":[]}`))
		return res, nil
	}
}

func (a *inviteRig) save(t *testing.T, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	return a.putDAV(t, []byte(body), hdr...)
}

func (a *inviteRig) remove(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return a.do(t.Context(), http.MethodDelete, a.url(), nil)
}

// lookups are the calls that saves with guests make beside a save's own:
// canonical addresses, keys, the mail settings.
func (a *inviteRig) lookups() [3]int {
	return [3]int{a.f.Calls(http.MethodGet, "/core/v4/addresses/canonical"), a.f.Calls(http.MethodGet, "/core/v4/keys"), a.f.Calls(http.MethodGet, "/mail/v4/settings")}
}

// wantNothing: no email, no draft, no write, and the journal as it was.
func (a *inviteRig) wantNothing(t *testing.T) {
	t.Helper()
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
	a.wantNobodyTold(t)
}

func (a *inviteRig) wantNobodyTold(t *testing.T) {
	t.Helper()
	if n, drafts := len(a.f.SentMail()), a.f.Calls(http.MethodPost, "/mail/v4/messages"); n != 0 || drafts != 0 {
		t.Errorf("%d emails and %d calls to make drafts, want none", n, drafts)
	}
	got, err := a.journal().Load()
	if err != nil || !reflect.DeepEqual(got, a.log) {
		t.Errorf("the journal holds %+v, %v; want %+v", got, err, a.log)
	}
}

// wantTold: rec's save passed every check and succeeded, its emails are the
// only ones that left, and nothing of it is left to do.
func (a *inviteRig) wantTold(t *testing.T, rec *httptest.ResponseRecorder, emails ...string) {
	t.Helper()
	if rec.Code != http.StatusCreated && rec.Code != http.StatusNoContent {
		t.Fatalf("answered %d %q, want a success", rec.Code, rec.Body)
	}
	if len(a.told) != 1 || !slices.Equal(a.told[0], emails) {
		t.Errorf("about to tell %v, want once %v", a.told, emails)
	}
	if got := a.emails(); !slices.Equal(got, emails) {
		t.Errorf("sent %v, want %v", got, emails)
	}
	if log, err := a.journal().Load(); err != nil || len(log.Runs) != len(a.log.Runs) || len(log.NotTold) != 0 {
		t.Errorf("the journal holds the runs %+v and %+v not told, %v; want %+v and nobody", log.Runs, log.NotTold, err, a.log.Runs)
	}
}

func isCanonical(req *http.Request) bool {
	return req.Method == http.MethodGet && req.URL.Path == "/core/v4/addresses/canonical"
}

// webGuests is a change of the guests made in Proton's web app: body written
// over the meeting's row, which keeps its key packets.
func (a *inviteRig) webGuests(t *testing.T, body string) {
	t.Helper()
	g := cache.Group{UID: meetUID}
	for _, row := range a.proton(t, meetUID) {
		g.Rows = append(g.Rows, cache.StoredRow{ID: row.ID, UID: row.UID, Start: row.Start, End: row.End, FullDay: row.FullDay, RRule: row.RRule, LastEdit: row.LastEditTime, Raw: row.Raw})
	}
	addr := a.f.AddressKeyRing()
	keys := service.GroupKeys{Calendar: a.f.CalendarKeyRing(a.cal), Own: func(email string) *crypto.KeyRing {
		if email == answerMe {
			return addr
		}
		return nil
	}}
	in, err := ical.ParseWrite([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	d := service.Defaults{Signer: addr, CalendarPrimary: a.f.CalendarKeyRing(a.cal), Now: t0, Own: func(email string) bool { return email == answerMe },
		Answers: true, Invites: true, Addresses: []string{answerMe}, Organizer: gpa.Address{Email: answerMe}, Canonical: func(email string) string { return email }}
	p, err := service.Plan(service.OpenGroup(g, keys), in, d)
	if err == nil && p.Invite != nil {
		p, err = service.PlanTold(service.OpenGroup(g, keys), p.Invite.Body, d)
	}
	if err != nil || len(p.Ops) == 0 {
		t.Fatalf("web edit plan: %d ops, %v", len(p.Ops), err)
	}
	res, err := events.Sync(context.Background(), a.pc, a.cal, a.f.MemberID(a.cal), p.Ops)
	if err != nil || events.FirstError(res) != nil {
		t.Fatalf("web edit: %v, %v", err, events.FirstError(res))
	}
}

// Every refusal that comes before the first email: its status, its code, the
// wait it asks for, and nothing sent, written or left in the journal.
func TestInviteRefusals(t *testing.T) {
	t.Parallel()
	unsettled := func(next time.Duration) func(*testing.T, *inviteRig) {
		return func(t *testing.T, a *inviteRig) {
			now := a.clk.Now()
			a.record(t, func(l *store.InviteLog) {
				l.Runs = append(l.Runs, store.InviteRun{ID: "run", CalendarID: a.cal, UID: meetUID, Step: store.InviteStepTold, Started: now, NextTry: now.Add(next)})
			})
		}
	}
	retitle := func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) }
	add := func(email string) func(*testing.T, *inviteRig) *httptest.ResponseRecorder {
		return func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, adding(a.body(t), sent(email)))
		}
	}
	create := func(guests ...string) func(*testing.T, *inviteRig) *httptest.ResponseRecorder {
		return func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, newMeeting(guests...))
		}
	}
	for _, tc := range []struct {
		name   string
		o      inviteOptions
		prep   func(*testing.T, *inviteRig)
		req    func(*testing.T, *inviteRig) *httptest.ResponseRecorder
		status int
		code   string
		retry  string   // Retry-After; "" for none
		reason []string // what the answer tells the person
		noKeys bool     // refused before any guest's keys are asked
		free   bool     // refused before anything is asked of Proton
	}{
		{name: "a guest added whom Proton cannot reach", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetUnreachable(dan) }, req: add(dan),
			status: 403, code: "guest-unreachable", reason: []string{dan}},
		{name: "two guests of a new meeting whom Proton cannot reach",
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetUnreachable(dan); a.f.SetUnreachable(bob) }, req: create(bob, cat, dan),
			status: 403, code: "guest-unreachable", reason: []string{bob, dan}},
		{name: "101 guests", req: create(crowd(101)...), status: 403, code: "too-many-guests", reason: []string{"100"}, noKeys: true},
		{name: "one guest more than the account's own limit", o: inviteOptions{Options: protontest.Options{RecipientLimit: 2}, guests: []string{bob, cat}},
			req: add(dan), status: 403, code: "too-many-guests", reason: []string{"2"}, noKeys: true},
		{name: "more guests than a day's emails", o: inviteOptions{Options: protontest.Options{RecipientLimit: 1000}}, req: create(crowd(301)...),
			status: 403, code: "too-many-guests", reason: []string{"300"}, noKeys: true},
		{name: "more guests than a day's emails, the hour's spent too", o: inviteOptions{Options: protontest.Options{RecipientLimit: 1000}},
			prep: func(t *testing.T, a *inviteRig) { a.counted(t, 30, 1, a.clk.Now()) }, req: create(crowd(301)...),
			status: 403, code: "too-many-guests", reason: []string{"300"}, free: true},
		{name: "one more guest than 130, over the limit already", o: inviteOptions{guests: crowd(130)}, req: add(dan),
			status: 403, code: "too-many-guests", reason: []string{"100"}, noKeys: true},
		{name: "a new title for 129 guests, one of 130 removed", o: inviteOptions{guests: crowd(130)},
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, titled(dropping(t, a.body(t), "g0@example.org")))
			}, status: 403, code: "too-many-guests", reason: []string{"100"}, noKeys: true},
		{name: "150 guests of a new meeting whom the app emails", req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			var lines []string
			for _, g := range crowd(150) {
				lines = append(lines, sent(g, "SCHEDULE-AGENT=CLIENT"))
			}
			return a.save(t, adding(newMeeting(), lines...))
		}, status: 403, code: "too-many-guests", reason: []string{"100"}, noKeys: true},
		{name: "a guest added whose address Proton refuses", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetCanonicalCode(dan, 2001) }, req: add(dan),
			status: 403, code: "guest-unreachable", reason: []string{dan}, noKeys: true},
		{name: "one whom the app emails, whose address Proton refuses", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetCanonicalCode(dan, 2001) },
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, adding(a.body(t), sent(dan, "SCHEDULE-AGENT=CLIENT")))
			}, status: 403, code: "guest-unreachable", reason: []string{dan}, noKeys: true},
		{name: "a guest added whose canonical address is not in the answer", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetCanonicalCode(dan, 0) }, req: add(dan), status: 503, retry: "30", noKeys: true},
		{name: "a Proton guest added who has no key", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.hook(nil, keyless(dan)) }, req: add(dan),
			status: 403, code: "guest-unreachable", reason: []string{dan}},
		{name: "a meeting of another calendar", o: inviteOptions{seed: func(f *protontest.Fake, _ string) {
			f.AddEvent(f.AddCalendar(f.Username, protontest.Calendar{Name: "Home"}), meeting(base, bob))
		}}, req: create(bob), status: 403, code: "invites-move"},
		{name: "the calendar's address is disabled", o: inviteOptions{guests: []string{bob}, seed: func(f *protontest.Fake, _ string) { f.DisableAddress(f.Username, answerMe) }},
			req: retitle, status: 403, code: "invites-address"},
		{name: "30 emails within the hour", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 1, 1, a.clk.Now().Add(-20*time.Minute))
			a.counted(t, 29, 1, a.clk.Now().Add(-10*time.Minute))
		}, req: retitle, status: 429, code: "too-many-invitations", retry: "2400", free: true},
		{name: "30 emails within the hour, a guest added", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 30, 1, a.clk.Now().Add(-20*time.Minute))
		}, req: add(dan), status: 429, code: "too-many-invitations", retry: "2400", free: true},
		{name: "30 emails within the hour, a guest replaced", o: inviteOptions{guests: []string{bob, cat}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 30, 1, a.clk.Now().Add(-20*time.Minute))
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, adding(dropping(t, a.body(t), bob), sent(dan)))
		}, status: 429, code: "too-many-invitations", retry: "2400", noKeys: true},
		{name: "30 emails within the hour, counted during the lookups", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			var once sync.Once
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if isLookup(req) {
					once.Do(func() { a.counted(t, 30, 1, a.clk.Now().Add(-20*time.Minute)) })
				}
				return nil, nil
			})
		}, req: retitle, status: 429, code: "too-many-invitations", retry: "2400"},
		{name: "300 recipients within the day, by a second", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 1, 300, a.clk.Now().Add(-24*time.Hour+time.Second))
		}, req: retitle, status: 429, code: "too-many-invitations", retry: "1", free: true},
		{name: "29 emails within the hour, two more", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 28, 1, a.clk.Now().Add(-10*time.Minute))
			a.counted(t, 1, 1, a.clk.Now().Add(-20*time.Minute))
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, adding(titled(a.body(t)), sent(dan)))
		}, status: 429, code: "too-many-invitations", retry: "2400"},
		{name: "30 emails within the hour, two more", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 1, 1, a.clk.Now().Add(-20*time.Minute))
			a.counted(t, 29, 1, a.clk.Now().Add(-10*time.Minute))
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, adding(titled(a.body(t)), sent(dan)))
		}, status: 429, code: "too-many-invitations", retry: "3000"},
		{name: "299 recipients today, two guests", o: inviteOptions{guests: []string{bob, cat}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 1, 100, a.clk.Now().Add(-3*time.Hour))
			a.counted(t, 1, 199, a.clk.Now().Add(-2*time.Hour))
		}, req: retitle, status: 429, code: "too-many-invitations", retry: "75600"},
		{name: "the meeting's last save is unsettled", o: inviteOptions{guests: []string{bob}}, prep: unsettled(10 * time.Minute), req: retitle,
			status: 503, code: "invitation-in-flight", retry: "600"},
		{name: "unsettled, its next try overdue", o: inviteOptions{guests: []string{bob}}, prep: unsettled(-time.Minute), req: retitle,
			status: 503, code: "invitation-in-flight", retry: "30"},
		{name: "a delete, unsettled", o: inviteOptions{guests: []string{bob}}, prep: unsettled(10 * time.Minute),
			req:    func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.remove(t) },
			status: 503, code: "invitation-in-flight", retry: "600"},
		{name: "a save that tells nobody, unsettled: the late write would undo it", o: inviteOptions{guests: []string{bob}}, prep: unsettled(10 * time.Minute),
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, adding(a.body(t), "TRANSP:TRANSPARENT"))
			},
			status: 503, code: "invitation-in-flight", retry: "600"},
		{name: "the canonical addresses cannot be read", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.hook(nil, failing(http.StatusInternalServerError, isCanonical)) }, req: add(dan),
			status: 503, retry: "30", noKeys: true},
		{name: "a guest's keys cannot be read", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.hook(nil, failing(http.StatusInternalServerError, isLookup)) }, req: retitle,
			status: 503, retry: "30"},
		{name: "Proton limits the rate of the lookups", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) {
				a.hook(nil, func(req *http.Request) (*http.Response, error) {
					if !isLookup(req) {
						return nil, nil
					}
					res := protonSays(req, http.StatusTooManyRequests, 2028)
					res.Header.Set("Retry-After", "300")
					return res, nil
				})
			}, req: retitle, status: 503, retry: "300"},
		{name: "no scope for mail", o: inviteOptions{guests: []string{bob}}, prep: func(_ *testing.T, a *inviteRig) { a.f.DenyMail(true) }, req: retitle,
			status: 503, retry: "30"},
		{name: "a guest added in the web app meanwhile", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			body := adding(a.body(t), sent(cat))
			var once sync.Once
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if isLookup(req) {
					once.Do(func() { a.webGuests(t, body) })
				}
				return nil, nil
			})
		}, req: retitle, status: 412},
		{name: "a key packet of the meeting changed", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.f.UpdateEvent(a.cal, a.proton(t, meetUID)[0].ID, meeting(base, bob))
		}, req: retitle, status: 403, code: "untrusted-key", noKeys: true},
		{name: "a name another event would be served at", req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.do(t.Context(), http.MethodPut, caldavURL("", answerID, a.cal, service.ObjectName(strings.Repeat("long/", 60))), []byte(newMeeting(bob)))
		}, status: 403, code: "bad-resource-name", noKeys: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, tc.o)
			if tc.prep != nil {
				tc.prep(t, a)
			}
			before := a.lookups()
			rec := tc.req(t, a)
			wantAnswer(t, rec, tc.status, tc.code)
			if got := rec.Header().Get("Retry-After"); got != tc.retry {
				t.Errorf("Retry-After %q, want %q", got, tc.retry)
			}
			for _, want := range tc.reason {
				contains(t, "the reason", rec.Body.Bytes(), want)
			}
			if got := a.lookups(); tc.noKeys && got[1] != before[1] || tc.free && got != before {
				t.Errorf("canonical, keys and settings calls went from %v to %v, want no keys read (nothing at all: %v)", before, got, tc.free)
			}
			if len(a.told) != 0 {
				t.Errorf("about to tell %v", a.told)
			}
			a.wantNothing(t)
		})
	}
}

// The very change a save asks for was made in the web app during its lookups:
// there is nothing left to write, nor to tell of here.
func TestInviteDoneInTheWebAppMeanwhile(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	body := titled(a.body(t))
	var once sync.Once
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) {
			once.Do(func() { a.webGuests(t, body) })
		}
		return nil, nil
	})
	wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	if h := a.wantGuests(t, bob); h.value("SUMMARY") != "Planning v2" {
		t.Errorf("Proton holds %q, want the web app's change", h.value("SUMMARY"))
	}
	a.wantNothing(t)
}

// Proton asking for a human verification during a lookup is told as such: a
// person must act, and no retry passes before.
func TestInviteLookupHumanVerification(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	body := titled(a.body(t))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if !isLookup(req) {
			return nil, nil
		}
		return protonSays(req, http.StatusUnprocessableEntity, api.CodeHumanVerification), nil
	})
	_, err := a.svc.PutObject(service.WithAccountURL(t.Context()), a.cal, service.ObjectName(meetUID), []byte(body), service.Precondition{})
	wantIs(t, err, service.ErrHumanVerification)
	contains(t, "the log", []byte(a.logs.String()), "before pcb can go on with an invitation")
	if h := a.health(t).HumanVerification; len(h) != 1 || h[0].Source != "write" {
		t.Errorf("human verification %+v, want the write's", h)
	}
	a.wantNothing(t)
}

// What is just within each limit is not refused: its emails leave.
func TestInviteWithinTheLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		o      inviteOptions
		prep   func(*testing.T, *inviteRig)
		req    func(*testing.T, *inviteRig) *httptest.ResponseRecorder
		emails []string
	}{
		{name: "as many guests as the limit, one named twice", o: inviteOptions{Options: protontest.Options{RecipientLimit: 2}},
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, newMeeting(dotted, bob, "eved@gmail.com"))
			}, emails: []string{"request:" + dotted + "," + bob}},
		{name: "29 emails within the hour, others before", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 20, 1, a.clk.Now().Add(-time.Hour))
			a.counted(t, 29, 1, a.clk.Now().Add(-59*time.Minute))
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) }, emails: []string{"update:" + bob}},
		{name: "300 recipients a day ago", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 1, 300, a.clk.Now().Add(-24*time.Hour))
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) }, emails: []string{"update:" + bob}},
		{name: "one guest removed of 130, over the limit", o: inviteOptions{guests: crowd(130)},
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, dropping(t, a.body(t), "g7@example.org"))
			}, emails: []string{"cancel:g7@example.org"}},
		{name: "a stored guest whose address Proton refuses", o: inviteOptions{guests: []string{bob, cat}},
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetCanonicalCode(bob, 2001) },
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, adding(titled(a.body(t)), sent(dan)))
			}, emails: []string{"update:" + bob + "," + cat, "request:" + dan}},
		{name: "an address of the account's own that Proton refuses", o: inviteOptions{guests: []string{bob}},
			prep: func(_ *testing.T, a *inviteRig) { a.f.SetCanonicalCode(answerMe, 2001) },
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, adding(a.body(t), sent(dan)))
			}, emails: []string{"request:" + dan}},
		{name: "298 recipients today, two guests", o: inviteOptions{guests: []string{bob, cat}}, prep: func(t *testing.T, a *inviteRig) {
			a.counted(t, 1, 298, a.clk.Now().Add(-23*time.Hour))
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) }, emails: []string{"update:" + bob + "," + cat}},
		{name: "another meeting's save is unsettled, and another calendar's", o: inviteOptions{guests: []string{bob}}, prep: func(t *testing.T, a *inviteRig) {
			a.record(t, func(l *store.InviteLog) {
				l.Runs = append(l.Runs, store.InviteRun{ID: "1", CalendarID: a.cal, UID: "other", NextTry: a.clk.Now()}, store.InviteRun{ID: "2", CalendarID: "other", UID: meetUID, NextTry: a.clk.Now()})
			})
		}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) }, emails: []string{"update:" + bob}},
		{name: "a meeting both calendars hold, changed", o: inviteOptions{guests: []string{bob}, seed: func(f *protontest.Fake, _ string) {
			f.AddEvent(f.AddCalendar(f.Username, protontest.Calendar{Name: "Home"}), meeting(base, bob))
		}}, req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) }, emails: []string{"update:" + bob}},
		{name: "a delete", o: inviteOptions{guests: []string{bob, cat}},
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.remove(t) }, emails: []string{"cancel:" + bob + "," + cat}},
		{name: "a guest removed, one added, a new title", o: inviteOptions{guests: []string{bob, cat}},
			req: func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
				return a.save(t, adding(titled(dropping(t, a.body(t), bob)), sent(dan)))
			}, emails: []string{"cancel:" + bob, "update:" + cat, "request:" + dan}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, tc.o)
			if tc.prep != nil {
				tc.prep(t, a)
			}
			a.wantTold(t, tc.req(t, a), tc.emails...)
		})
	}
}

// A guest pcb stored whom the app sends back under another spelling is the
// same guest: an ordinary save is not refused, and they are told as one who
// stays.
func TestInviteRespeltGuestIsNotRefused(t *testing.T) {
	t.Parallel()
	respelt := func(t *testing.T, a *inviteRig) string {
		return strings.Replace(edits(t, a.body(t), "mailto:"+dotted), "mailto:"+dotted, "mailto:eved@gmail.com", 1)
	}
	t.Run("with a new title", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{dotted, bob}})
		rec := a.do(t.Context(), http.MethodGet, a.url(), nil)
		a.wantTold(t, a.save(t, titled(respelt(t, a)), "If-Match", rec.Header().Get("ETag")), "update:"+dotted+","+bob)
	})
	t.Run("nothing else changed", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{dotted, bob}})
		// The rate is spent: nobody is told, so it does not matter.
		a.counted(t, 30, 1, a.clk.Now())
		// The first save of a row pcb did not write writes it as pcb does.
		wantAnswer(t, a.save(t, a.body(t)), http.StatusNoContent, "")
		written := a.order()
		body, before := respelt(t, a), a.lookups()
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		if got := a.lookups(); got != [3]int{before[0] + 1, before[1], before[2]} {
			t.Errorf("canonical, keys and settings calls went from %v to %v, want one canonical call more", before, got)
		}
		if got := a.order(); !slices.Equal(got, written) || len(a.told) != 0 {
			t.Errorf("writes %v then %v, about to tell %v; want no more writes and nobody", written, got, a.told)
		}
		a.wantNobodyTold(t)
	})
}

// edits is body, which must hold old.
func edits(t *testing.T, body, old string) string {
	t.Helper()
	contains(t, "the served meeting", []byte(body), old)
	return body
}

// A guest who stays or is removed and whom Proton cannot reach does not stop
// the save: they are left out of the emails, and named for the activity.
func TestInviteUnreachableGuestWhoStays(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		guests []string
		req    func(*testing.T, *inviteRig) *httptest.ResponseRecorder
		emails []string // none: nobody is left to tell, an ordinary write
		check  func(*testing.T, *inviteRig)
	}{
		{"a new title", []string{bob, cat}, func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) },
			[]string{"update:" + cat}, nil},
		{"removed, with a new title", []string{bob, cat}, func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, titled(dropping(t, a.body(t), bob)))
		}, []string{"update:" + cat}, nil},
		{"a delete", []string{bob, cat}, func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.remove(t) }, []string{"cancel:" + cat}, nil},
		{"removed", []string{bob, cat}, func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, dropping(t, a.body(t), bob))
		}, nil, func(t *testing.T, a *inviteRig) {
			if got := a.body(t); strings.Contains(got, bob) || !strings.Contains(got, cat) {
				t.Errorf("the meeting is\n%s\nwant it without %s, with %s", got, bob, cat)
			}
		}},
		{"the only guest, a new title", []string{bob}, func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) },
			nil, func(t *testing.T, a *inviteRig) {
				contains(t, "the meeting", []byte(a.body(t)), "SUMMARY:Planning v2")
				contains(t, "the meeting", []byte(a.body(t)), "mailto:"+bob)
			}},
		{"the only guest, a delete", []string{bob}, func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.remove(t) },
			nil, func(t *testing.T, a *inviteRig) {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton still holds %d rows", len(rows))
				}
			}},
	} {
		for how, lost := range map[string]func(*inviteRig){
			"Proton refuses their address":    func(a *inviteRig) { a.f.SetUnreachable(bob) },
			"their Proton address has no key": func(a *inviteRig) { a.hook(nil, keyless(bob)) },
		} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				a := newInviteRig(t, inviteOptions{guests: tc.guests})
				lost(a)
				rec := tc.req(t, a)
				if tc.emails != nil {
					a.wantTold(t, rec, tc.emails...)
					kind, to, _ := strings.Cut(tc.emails[0], ":")
					a.wantActivity(t, map[string]string{"update": "update", "cancel": "cancellation"}[kind]+"-sent "+to, "guests-not-told "+bob)
					if len(a.skipped) != 1 || !slices.Equal(a.skipped[0], []string{bob}) {
						t.Errorf("skipped %v, want %s", a.skipped, bob)
					}
					return
				}
				wantAnswer(t, rec, http.StatusNoContent, "")
				if len(a.told) != 0 || !slices.Equal(a.order(), []string{"sync"}) {
					t.Errorf("about to tell %v, writes %v; want one write alone", a.told, a.order())
				}
				a.wantActivity(t, "guests-not-told "+bob)
				a.wantNobodyTold(t)
				tc.check(t, a)
			})
		}
	}
}

// The refusal that names a guest tells the client, never the log: neither the
// CalDAV server's nor the service's.
func TestInviteUnreachableNeverLogged(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
	a.h = caldav.Handler(oneLocal{a.svc}, caldav.Options{Logger: slog.New(slog.NewTextHandler(a.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	a.f.SetUnreachable(dan)
	a.f.SetUnreachable(bob)
	rec := a.save(t, adding(a.body(t), sent(dan)))
	wantAnswer(t, rec, http.StatusForbidden, "guest-unreachable")
	contains(t, "the answer", rec.Body.Bytes(), dan)
	a.save(t, titled(a.body(t))) // bob is skipped
	// A lookup that fails otherwise: a transport's error holds the URL, and
	// the URL the address.
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if isLookup(req) || isCanonical(req) {
			return nil, errReset
		}
		return nil, nil
	})
	wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusServiceUnavailable, "")
	wantAnswer(t, a.save(t, adding(a.body(t), sent(dan))), http.StatusServiceUnavailable, "")
	log := a.logs.String()
	for _, want := range []string{"code=pcb:guest-unreachable", "reason=", "the service could not answer"} {
		contains(t, "the log", []byte(log), want)
	}
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "@") || strings.Contains(line, "%40") {
			t.Errorf("the log holds an address: %s", line)
		}
	}
}

// A guest added whom nobody emails (the app emails them itself, or the
// meeting is over) is an ordinary write, but for the canonical address their
// token stands on and the limit of guests: no keys are read, no turn is waited for, nothing counts in
// the rate, and the guest is stored.
func TestInviteQuietGuestIsStored(t *testing.T) {
	t.Parallel()
	past := t0.Add(-48 * time.Hour).Unix()
	token := mail.AttendeeToken(meetUID, "eved@gmail.com")
	for _, tc := range []struct {
		name   string
		o      inviteOptions
		body   func(*testing.T, *inviteRig) string
		status int
	}{
		{"added to a meeting", inviteOptions{guests: []string{bob}}, func(t *testing.T, a *inviteRig) string {
			return adding(a.body(t), sent(dotted, "SCHEDULE-AGENT=CLIENT"))
		}, http.StatusNoContent},
		{"the guest of a new meeting", inviteOptions{}, func(*testing.T, *inviteRig) string {
			return adding(newMeeting(), sent(dotted, "SCHEDULE-AGENT=CLIENT"))
		}, http.StatusCreated},
		{"added to a meeting that is over", inviteOptions{guests: []string{bob}, start: past}, func(t *testing.T, a *inviteRig) string {
			return adding(a.body(t), sent(dotted))
		}, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, tc.o)
			// The rate is spent, and an answer holds the account's turn.
			a.counted(t, 30, 10, a.clk.Now())
			release, err := a.svc.HoldAnswers(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			body, before := tc.body(t, a), a.lookups()
			url := a.url()
			if tc.status == http.StatusCreated { // at a name of the app's own, as any create
				url = caldavURL("", answerID, a.cal, "chosen.ics")
			}
			wantAnswer(t, a.do(t.Context(), http.MethodPut, url, []byte(body)), tc.status, "")
			if got := a.lookups(); got != [3]int{before[0] + 1, before[1], before[2] + 1} {
				t.Errorf("canonical, keys and settings calls went from %v to %v, want one canonical and one settings call more", before, got)
			}
			if o := a.order(); !slices.Equal(o, []string{"sync"}) || len(a.told) != 0 {
				t.Errorf("writes %v, about to tell %v; want one sync and nobody", o, a.told)
			}
			rows := a.proton(t, meetUID)
			if len(rows) != 1 || !strings.Contains(string(rows[0].Raw), `"`+token+`"`) {
				t.Errorf("Proton holds %s, want a guest under the token of the canonical address %s", raws(rows), token)
			}
			got := a.do(t.Context(), http.MethodGet, url, nil)
			contains(t, "the served meeting", []byte(unfold(got.Body.String())), "mailto:"+dotted)
			a.wantNobodyTold(t)
		})
	}
}

// With the switch off, or on the compatibility URLs, nothing changes: no new
// call to Proton, no turn waited for, no new refusal, whatever the journal
// holds of other meetings.
func TestInviteOffMakesNoNewCall(t *testing.T) {
	t.Parallel()
	for name, compat := range map[string]bool{"the switch off": false, "a compatibility URL": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob}})
			setInvites(t, a.env, true, compat)
			url := a.url()
			if compat {
				url = strings.Replace(url, "/dav/"+answerID+"/", "/dav/", 1)
			}
			a.record(t, func(l *store.InviteLog) {
				l.Runs = append(l.Runs, store.InviteRun{ID: "run", CalendarID: a.cal, UID: "another", NextTry: a.clk.Now().Add(time.Hour)})
			})
			release, err := a.svc.HoldAnswers(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			body := unfold(a.do(t.Context(), http.MethodGet, url, nil).Body.String())
			before := a.lookups()
			for _, r := range []struct {
				name, method, body string
				status             int
				code               string
			}{
				{"a guest added", http.MethodPut, adding(body, sent(dan)), http.StatusForbidden, "attendee-change"},
				{"a guest pcb would not email", http.MethodPut, adding(body, sent(dan, "SCHEDULE-AGENT=CLIENT")), http.StatusForbidden, "attendee-change"},
				{"a title", http.MethodPut, titled(body), http.StatusNoContent, ""},
				{"a delete", http.MethodDelete, "", http.StatusNoContent, ""},
			} {
				rec := a.do(t.Context(), r.method, url, []byte(r.body))
				if rec.Code != r.status || r.code != "" && !strings.Contains(rec.Body.String(), r.code) {
					t.Errorf("%s = %d %s, want %d %s", r.name, rec.Code, rec.Body, r.status, r.code)
				}
			}
			if got := a.lookups(); got != before {
				t.Errorf("canonical, keys and settings calls went from %v to %v, want none more", before, got)
			}
			if o := a.order(); !slices.Equal(o, []string{"sync", "sync"}) {
				t.Errorf("writes %v, want the title's and the delete's", o)
			}
			a.wantNobodyTold(t)
		})
	}
}

// While a save of the meeting is unsettled its late write would undo any other,
// so nothing of pcb's writes it, a calendar app on whatever URL and with
// whatever switches, or an agent. Once it is settled they do.
func TestInviteInFlightWhoeverSaves(t *testing.T) {
	t.Parallel()
	compat := func(a *inviteRig) string { return strings.Replace(a.url(), "/dav/"+answerID+"/", "/dav/", 1) }
	own := func(a *inviteRig) string { return a.url() }
	app := func(url func(*inviteRig) string, method string) func(*testing.T, *inviteRig) error {
		return func(t *testing.T, a *inviteRig) error {
			body := ""
			if method == http.MethodPut {
				body = titled(unfold(a.do(t.Context(), http.MethodGet, url(a), nil).Body.String()))
			}
			rec := a.do(t.Context(), method, url(a), []byte(body))
			if rec.Code == http.StatusNoContent {
				return nil
			}
			wantAnswer(t, rec, http.StatusServiceUnavailable, "invitation-in-flight")
			if got := rec.Header().Get("Retry-After"); got != "600" {
				t.Errorf("Retry-After %q, want 600", got)
			}
			return &service.WriteRefusal{Code: service.RefuseInvitationInFlight}
		}
	}
	ref := func(a *inviteRig) service.EventRef { return service.EventRef{CalendarID: a.cal, UID: meetUID} }
	agentEdits := func(t *testing.T, a *inviteRig) error {
		_, err := a.svc.UpdateEvent(t.Context(), ref(a), a.object(t, meetUID).ETag, service.ScopeSeries, service.EventFields{Summary: ptr("Planning v2")}, false)
		return err
	}
	agentDeletes := func(t *testing.T, a *inviteRig) error {
		_, err := a.svc.DeleteEvent(t.Context(), ref(a), a.object(t, meetUID).ETag, service.ScopeSeries, false)
		return err
	}
	for _, tc := range []struct {
		name             string
		answers, invites bool
		save             func(*testing.T, *inviteRig) error
	}{
		{"a save on a compatibility URL", true, true, app(compat, http.MethodPut)},
		{"a delete on a compatibility URL", true, true, app(compat, http.MethodDelete)},
		{"a save, invites off", true, false, app(own, http.MethodPut)},
		{"a delete, invites off", true, false, app(own, http.MethodDelete)},
		{"a save, answers off", false, true, app(own, http.MethodPut)},
		{"a delete, answers off", false, true, app(own, http.MethodDelete)},
		{"an agent's edit", true, true, agentEdits},
		{"an agent's delete", true, true, agentDeletes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob}})
			setInvites(t, a.env, tc.answers, tc.invites)
			a.record(t, func(l *store.InviteLog) {
				l.Runs = append(l.Runs, store.InviteRun{ID: "run", CalendarID: a.cal, UID: meetUID, Step: store.InviteStepTold, NextTry: a.clk.Now().Add(10 * time.Minute)})
			})
			wantRefusalCode(t, tc.save(t, a), service.RefuseInvitationInFlight)
			a.wantNothing(t)
			a.record(t, func(l *store.InviteLog) { l.Runs = nil })
			if err := tc.save(t, a); err != nil {
				t.Fatalf("once settled: %v", err)
			}
			if o := a.order(); !slices.Equal(o, []string{"sync"}) {
				t.Errorf("once settled, writes %v, want the save's", o)
			}
		})
	}
}

// A journal that cannot be opened may hold a run of the meeting, or what its
// guests were told: a save of an event with guests waits, with invites on. Any
// other goes on as without a journal, and the log says so once.
func TestInviteJournalUnreadable(t *testing.T) {
	t.Parallel()
	const said = "whether an earlier save of the event is unfinished cannot be told"
	compat := func(a *inviteRig) string { return strings.Replace(a.url(), "/dav/"+answerID+"/", "/dav/", 1) }
	put := func(change func(*testing.T, string) string) func(*testing.T, *inviteRig, string) *httptest.ResponseRecorder {
		return func(t *testing.T, a *inviteRig, url string) *httptest.ResponseRecorder {
			body := unfold(a.do(t.Context(), http.MethodGet, url, nil).Body.String())
			return a.do(t.Context(), http.MethodPut, url, []byte(change(t, body)))
		}
	}
	title := put(func(_ *testing.T, body string) string { return titled(body) })
	del := func(t *testing.T, a *inviteRig, url string) *httptest.ResponseRecorder {
		return a.do(t.Context(), http.MethodDelete, url, nil)
	}
	create := func(body string) func(*testing.T, *inviteRig, string) *httptest.ResponseRecorder {
		return func(t *testing.T, a *inviteRig, url string) *httptest.ResponseRecorder {
			return a.do(t.Context(), http.MethodPut, url, []byte(body))
		}
	}
	guest := inviteOptions{guests: []string{bob}}
	hidden := inviteOptions{seed: func(f *protontest.Fake, cal string) {
		ev := meeting(base, bob)
		ev.BrokenPart = protontest.AttendeesPart
		f.AddEvent(cal, ev)
	}}
	none := inviteOptions{seed: func(f *protontest.Fake, cal string) { f.AddEvent(cal, meeting(base)) }}
	invited := inviteOptions{seed: func(f *protontest.Fake, cal string) {
		ev := meeting(base, bob)
		ev.AddressKeyPacket = true
		ev.Card = strings.Replace(ev.Card, "ORGANIZER;CN=Me:mailto:"+answerMe, "ORGANIZER:mailto:boss@example.org", 1)
		f.AddEvent(cal, ev)
	}}
	for _, tc := range []struct {
		name   string
		o      inviteOptions
		off    bool
		compat bool
		save   func(*testing.T, *inviteRig, string) *httptest.ResponseRecorder
		status int
	}{
		{"a title, its guest stored", guest, false, false, title, 503},
		{"its last guest taken off", guest, false, false, put(func(t *testing.T, body string) string { return dropping(t, body, bob) }), 503},
		{"a delete, its guest stored", guest, false, false, del, 503},
		{"a delete, its guests unreadable", hidden, false, false, del, 503},
		{"a first guest", none, false, false, put(func(_ *testing.T, body string) string { return adding(body, sent(bob)) }), 503},
		{"a new meeting", inviteOptions{}, false, false, create(newMeeting(bob)), 503},
		{"a new event", inviteOptions{}, false, false, create(newMeeting()), 201},
		{"a new event, the person alone on it", inviteOptions{}, false, false, create(newMeeting(answerMe)), 201},
		{"a title, without guests", none, false, false, title, 204},
		{"a delete, without guests", none, false, false, del, 204},
		{"a delete of someone else's invitation", invited, false, false, del, 204},
		{"a title, invites off", guest, true, false, title, 204},
		{"a delete, invites off", guest, true, false, del, 204},
		{"a title on a compatibility URL", guest, false, true, title, 204},
		{"a delete on a compatibility URL", guest, false, true, del, 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, tc.o)
			setInvites(t, a.env, true, !tc.off)
			garbage := []byte("garbage")
			if err := os.WriteFile(a.journal().Path, garbage, 0o600); err != nil {
				t.Fatal(err)
			}
			url := a.url()
			if tc.compat {
				url = compat(a)
			}
			rec := tc.save(t, a, url)
			if rec.Code != tc.status {
				t.Fatalf("answered %d %q, want %d", rec.Code, rec.Body, tc.status)
			}
			writes, lines := []string{"sync"}, 1
			if tc.status == http.StatusServiceUnavailable {
				writes, lines = nil, 0
			}
			if o := a.order(); !slices.Equal(o, writes) {
				t.Errorf("writes %v, want %v", o, writes)
			}
			if got := strings.Count(a.logs.String(), said); got != lines {
				t.Errorf("the log says %d times that the journal was not read, want %d:\n%s", got, lines, a.logs.String())
			}
			a.wantQuietLog(t)
			if n := len(a.f.SentMail()); n != 0 {
				t.Errorf("%d emails left, want none", n)
			}
			if got, err := os.ReadFile(a.journal().Path); err != nil || !bytes.Equal(got, garbage) {
				t.Errorf("the journal is now %q, %v; want it left as it was", got, err)
			}
		})
	}
}

// A save and a delete are planned with every address of the account, one
// without its key included: that is how the person is told from the guests.
func TestInvitePlansWithTheAccountsAddresses(t *testing.T) {
	t.Parallel()
	const keyless = "old@proton.local"
	a := newInviteRig(t, inviteOptions{guests: []string{bob}, seed: func(f *protontest.Fake, _ string) { f.AddKeylessAddress(f.Username, keyless) }})
	var seen [][]string
	a.svc.OnPlan(func(addresses []string) { seen = append(seen, addresses) })
	for _, req := range []func(*testing.T) *httptest.ResponseRecorder{
		func(t *testing.T) *httptest.ResponseRecorder { return a.save(t, titled(a.body(t))) },
		a.remove,
	} {
		seen = nil
		wantAnswer(t, req(t), http.StatusNoContent, "")
		if len(seen) < 2 {
			t.Fatalf("planned %d times, want before the lookups and after", len(seen))
		}
		for _, got := range seen {
			if !slices.Contains(got, answerMe) || !slices.Contains(got, keyless) {
				t.Errorf("planned with the addresses %v, want %s and %s", got, answerMe, keyless)
			}
		}
	}
}

// The canonical addresses are asked 50 at a time at most, the account's own
// included, and the guests' keys 8 at a time at most.
func TestInviteLookupsAreBounded(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{})
	var guests []string
	for i := range 60 {
		guests = append(guests, "g"+strconv.Itoa(i)+"@example.org")
	}
	var (
		mu         sync.Mutex
		asked      []string
		calls      []int
		now, most  int
		keys       int
		full, open = make(chan struct{}), make(chan struct{})
	)
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		switch {
		case isCanonical(req):
			mu.Lock()
			emails := req.URL.Query()["Emails[]"]
			asked, calls = append(asked, emails...), append(calls, len(emails))
			mu.Unlock()
		case isLookup(req):
			mu.Lock()
			keys++
			now++
			most = max(most, now)
			if keys == 8 {
				close(full)
				time.AfterFunc(50*time.Millisecond, func() { close(open) }) // time for a ninth to come
			}
			mu.Unlock()
			select {
			case <-open:
			case <-time.After(waitLimit):
			}
			mu.Lock()
			now--
			mu.Unlock()
		}
		return nil, nil
	})
	a.wantTold(t, a.save(t, newMeeting(guests...)), "request:"+strings.Join(guests, ","))
	await(t, full, "eight lookups at once")
	if most != 8 || keys != 60 {
		t.Errorf("%d lookups, %d at once; want 60, 8 at once", keys, most)
	}
	if len(calls) != 2 || slices.Max(calls) > 50 {
		t.Errorf("canonical addresses asked by %v, want 2 calls of at most 50", calls)
	}
	for _, want := range append(guests, answerMe) {
		if !slices.Contains(asked, want) {
			t.Errorf("the canonical form of %s was not asked", want)
		}
	}
}

// waiting starts a save while an answer holds the account's turn, and returns
// once it is planned; its result lets it run after before, and returns its
// answer.
func (a *inviteRig) waiting(t *testing.T, ctx context.Context, body string) func(before func()) *httptest.ResponseRecorder {
	t.Helper()
	release, err := a.svc.HoldAnswers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	refreshed := make(chan struct{})
	var once sync.Once
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if a.isReadBack(req) {
			once.Do(func() { close(refreshed) })
		}
		return nil, nil
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- a.do(ctx, http.MethodPut, a.url(), []byte(body)) }()
	await(t, refreshed, "the save's refresh")
	// The save holds the calendar's lock from its refresh to its plan, and
	// waits for its turn without it.
	unlock, err := a.svc.LockCalendar(t.Context(), a.cal)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	return func(before func()) *httptest.ResponseRecorder {
		if before != nil {
			before()
		}
		release()
		select {
		case rec := <-done:
			return rec
		case <-time.After(waitLimit):
			t.Fatal("the save did not end")
			return nil
		}
	}
}

// What changed while a save waited for its turn is seen when the turn comes:
// nothing is asked of Proton for a save that no longer holds.
func TestInviteChangedWhileWaitingItsTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *inviteRig)
		status int
	}{
		{"the switch turned off", func(t *testing.T, a *inviteRig) { setInvites(t, a.env, true, false) }, http.StatusPreconditionFailed},
		{"answers turned off", func(t *testing.T, a *inviteRig) { setInvites(t, a.env, false, true) }, http.StatusPreconditionFailed},
		{"another account logged in", func(t *testing.T, a *inviteRig) {
			was := ""
			set := func(id string) {
				if err := store.UpdateState(a.dirs.State, func(s *store.State) error { was, s.AccountID = s.AccountID, id; return nil }); err != nil {
					t.Error(err)
				}
			}
			set("another-account")
			t.Cleanup(func() { set(was) })
		}, http.StatusServiceUnavailable},
		{"logged out", func(t *testing.T, a *inviteRig) {
			go func() { // the logout waits for the end of the pass the rig holds
				select {
				case a.s.resume <- struct{}{}:
				case <-t.Context().Done():
				}
			}()
			if _, err := a.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
				t.Fatal(err)
			}
			if err := <-a.s.done; err == nil || !strings.Contains(err.Error(), "not logged in") {
				t.Errorf("Serve = %v, want it to end not logged in", err)
			}
			a.s.done <- nil // for the rig's cleanup
		}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob}})
			run := a.waiting(t, t.Context(), titled(a.body(t)))
			var before [3]int
			rec := run(func() { tc.change(t, a); before = a.lookups() })
			wantAnswer(t, rec, tc.status, "")
			retry := ""
			if tc.status == http.StatusServiceUnavailable {
				retry = "30"
			}
			if got := rec.Header().Get("Retry-After"); got != retry {
				t.Errorf("Retry-After %q, want %q", got, retry)
			}
			if got := a.lookups(); got != before {
				t.Errorf("canonical, keys and settings calls went from %v to %v, want none more", before, got)
			}
			a.wantNothing(t)
		})
	}
}

// Another email of the account that takes longer than the budget: the save is
// told to come back, and one that comes back passes.
func TestInviteTurnTaken503(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob}})
	a.svc.OnInviteBudget(func(stage string, spend func()) {
		if stage == "turn" {
			spend()
		}
	})
	release, err := a.svc.HoldAnswers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	body := titled(a.body(t))
	rec := a.save(t, body)
	release()
	wantAnswer(t, rec, http.StatusServiceUnavailable, "invitation-in-flight")
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After %q, want 30", got)
	}
	a.wantNothing(t)
	a.svc.OnInviteBudget(nil)
	a.wantTold(t, a.save(t, body), "update:"+bob)
}

// A slow lookup holds up neither the calendar's sync nor its other writes.
func TestInviteLookupLeavesTheCalendarFree(t *testing.T) {
	t.Parallel()
	for name, is := range map[string]func(*http.Request) bool{"the canonical addresses": isCanonical, "the keys": isLookup} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob}})
			body := adding(a.body(t), sent(dan))
			var once sync.Once
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if is(req) {
					once.Do(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
						defer cancel()
						unlock, err := a.svc.LockCalendar(ctx, a.cal)
						if err != nil {
							t.Errorf("the calendar's lock is held during the lookup: %v", err)
							return
						}
						unlock()
					})
				}
				return nil, nil
			})
			a.wantTold(t, a.save(t, body), "request:"+dan)
		})
	}
}

// A lookup that outlasts its budget is 503, and a client that hangs up during
// one, or before its turn, leaves nothing behind: nothing sent or recorded,
// and neither the account's turn nor the calendar's lock held.
func TestInviteCutShortLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		at      func(*http.Request) bool
		hangsUp bool
	}{
		{"out of time, the canonical addresses", isCanonical, false},
		{"out of time, the keys", isLookup, false},
		{"hung up, the canonical addresses", isCanonical, true},
		{"hung up, the keys", isLookup, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob}})
			var spend func() // ends the lookups' budget
			a.svc.OnInviteBudget(func(stage string, end func()) {
				if stage == "lookups" {
					spend = end
				}
			})
			body := adding(a.body(t), sent(dan))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reached := make(chan struct{})
			var once sync.Once
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if !tc.at(req) {
					return nil, nil
				}
				once.Do(func() { close(reached) })
				if tc.hangsUp {
					cancel()
				} else {
					spend()
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			rec := a.do(ctx, http.MethodPut, a.url(), []byte(body))
			await(t, reached, "the lookup")
			if !tc.hangsUp {
				wantAnswer(t, rec, http.StatusServiceUnavailable, "")
				if got := rec.Header().Get("Retry-After"); got != "30" {
					t.Errorf("Retry-After %q, want 30", got)
				}
			}
			a.wantNothing(t)
			a.hook(nil, nil)
			a.wantTold(t, a.save(t, body), "request:"+dan)
		})
	}
	t.Run("hung up before its turn", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{bob}})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body := titled(a.body(t))
		run, before := a.waiting(t, ctx, body), a.lookups()
		run(cancel)
		if got := a.lookups(); got != before {
			t.Errorf("canonical, keys and settings calls went from %v to %v, want none more", before, got)
		}
		a.wantNothing(t)
	})
}

// The first lookup that fails ends the others, and the save is told of that
// failure: neither of the lookups it cut short nor of a guest Proton cannot
// reach.
func TestInviteFirstFailedLookupEndsTheOthers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, code int
		retry        string
	}{
		{http.StatusInternalServerError, 0, "30"},
		{http.StatusTooManyRequests, 2028, "300"}, // told from the others by its wait
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{})
			guests := crowd(30)
			a.f.SetUnreachable(guests[0])
			var (
				mu    sync.Mutex
				asked = map[string]bool{}
				held  int
				full  = make(chan struct{})
			)
			a.hook(nil, func(req *http.Request) (*http.Response, error) {
				if !isLookup(req) {
					return nil, nil
				}
				email := req.URL.Query().Get("Email")
				mu.Lock()
				asked[email] = true
				mu.Unlock()
				switch email {
				case guests[0]:
					return nil, nil
				case guests[1]: // fails once the seven others wait for an answer
					select {
					case <-full:
					case <-time.After(waitLimit):
					}
					res := protonSays(req, tc.status, tc.code)
					res.Header.Set("Retry-After", tc.retry)
					return res, nil
				}
				mu.Lock()
				if held++; held == 7 {
					close(full)
				}
				mu.Unlock()
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-time.After(waitLimit):
					t.Errorf("the lookup of %s was not cut short", email)
					return nil, nil
				}
			})
			rec := a.save(t, newMeeting(guests...))
			wantAnswer(t, rec, http.StatusServiceUnavailable, "")
			if got := rec.Header().Get("Retry-After"); got != tc.retry {
				t.Errorf("Retry-After %q, want the failed lookup's %q", got, tc.retry)
			}
			if len(asked) != 9 {
				t.Errorf("%d guests looked up, want 9: none once one failed", len(asked))
			}
			a.wantNothing(t)
		})
	}
}

// lookupPanics is a bug in a lookup. Its text must reach no log.
func lookupPanics() { panic("about " + dan) }

// A panic in a lookup, which runs on a goroutine of its own, reaches the
// guards of the goroutine that saves, with the stack of where it happened:
// pcb goes on, and the account's turn and the calendar's lock are free.
func TestInviteLookupPanicReachesTheGuards(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}})
	body := titled(a.body(t))
	other, cut := make(chan struct{}), make(chan struct{})
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if !isLookup(req) {
			return nil, nil
		}
		if req.URL.Query().Get("Email") == bob {
			select { // one not started yet would not be there to cut short
			case <-other:
			case <-time.After(waitLimit):
			}
			lookupPanics()
		}
		close(other)
		select {
		case <-req.Context().Done():
			close(cut)
			return nil, req.Context().Err()
		case <-time.After(waitLimit):
			return nil, nil
		}
	})
	var log bytes.Buffer
	err := service.ServeGuarded(slog.New(slog.NewTextHandler(&log, nil)), "a save", func() error {
		a.save(t, body)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "internal error in a save") {
		t.Fatalf("the save = %v, want its panic", err)
	}
	for _, want := range []string{"panic_type=string", "service_test.lookupPanics"} {
		contains(t, "the log", log.Bytes(), want)
	}
	if strings.Contains(log.String(), dan) {
		t.Errorf("the log holds the panic's text:\n%s", log.String())
	}
	await(t, cut, "the end of the other lookup")
	a.wantNothing(t)
	a.hook(nil, nil)
	a.wantTold(t, a.save(t, body), "update:"+bob+","+cat)
}
