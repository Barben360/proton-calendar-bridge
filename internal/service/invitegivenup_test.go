package service_test

// What follows a save of a meeting that pcb gave up (inviteloop.go): the next
// saves and deletes, wherever they are made, until every guest holds what Proton
// does.

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// givenUp makes a's meeting as change does, its emails gone and its write refused
// for good until pcb gives it up.
func (a *inviteRig) givenUp(t *testing.T, change func(*testing.T, string) string) {
	t.Helper()
	body := ""
	if change != nil {
		body = change(t, a.body(t))
	}
	var mu sync.Mutex
	sent, refuse := false, syncFails(a, http.StatusUnprocessableEntity, 2001)
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		sent = true
		return send()
	}, func(req *http.Request) (*http.Response, error) { // what comes before the emails lands
		mu.Lock()
		defer mu.Unlock()
		if !sent {
			return nil, nil
		}
		return refuse(req)
	})
	if change == nil {
		wantAnswer(t, a.remove(t), http.StatusNoContent, "")
	} else {
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	}
	a.waited(t, 0)
	a.hook(nil, nil)
	if r := a.runs(t).Runs; len(r) == 0 || last(r).GivenUp.IsZero() {
		t.Fatalf("precondition: the journal holds %+v, want the save given up", r)
	}
}

// numbered are the emails sent from the nth on: "kind:guests#SEQUENCE", with
// "@date" before the number for one occurrence.
func (a *inviteRig) numbered(t *testing.T, n int) []string {
	t.Helper()
	out := a.emails()
	for i, m := range a.f.SentMail() {
		_, evs := a.icsOf(t, i, m.To[0])
		if rid := line(evs[0], "RECURRENCE-ID"); rid != "" {
			out[i] += "@" + rid
		}
		out[i] += "#" + line(evs[0], "SEQUENCE")
	}
	return out[min(n, len(out)):]
}

// wantNamed: the guests whose last email of the meeting, a single one, is not
// what Proton holds are named, and Health names them and nobody else.
func (a *inviteRig) wantNamed(t *testing.T, named ...string) {
	t.Helper()
	guests, now := []string(nil), ""
	seen := func(value func(string) string) string {
		return value("SEQUENCE") + " " + value("DTSTART") + " " + value("SUMMARY")
	}
	if len(a.proton(t, meetUID)) > 0 {
		h := a.held(t)
		guests, now = h.guests(), seen(h.value)
	}
	holds := map[string]string{} // by guest: what the last email says; "": cancelled
	for i, m := range a.f.SentMail() {
		for _, to := range m.To {
			method, evs := a.icsOf(t, i, to)
			holds[to] = seen(func(name string) string { return line(evs[0], name) })
			if method == "CANCEL" {
				holds[to] = ""
			}
		}
	}
	var wrong []string
	for to, what := range holds {
		if on := slices.Contains(guests, to); on && what != now || !on && what != "" {
			wrong = append(wrong, to)
		}
	}
	slices.Sort(wrong)
	want := slices.Sorted(slices.Values(named))
	if !slices.Equal(wrong, want) {
		t.Errorf("%v hold something else than Proton (%q), want %v; emails %v", wrong, now, want, a.numbered(t, 0))
	}
	var shown []string
	list := a.invitesShown(t)
	for _, p := range list {
		shown = append(shown, p.Guests...)
	}
	slices.Sort(shown)
	if !slices.Equal(shown, want) || len(list) > 1 {
		t.Errorf("Health says %+v, want one alert about %v", list, want)
	}
}

func hour(t *testing.T, body string) string { return hourLater(t, body) }
func title3(_ *testing.T, body string) string {
	return strings.Replace(body, "SUMMARY:Planning", "SUMMARY:Planning v3", 1)
}
func withoutCat(t *testing.T, body string) string { return dropping(t, body, cat) }
func inviting(_ *testing.T, body string) string   { return adding(body, sent(dora)) }
func alarmed(_ *testing.T, body string) string {
	return strings.Replace(body, "END:VEVENT", "BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT7M\r\nEND:VALARM\r\nEND:VEVENT", 1)
}

// Ruling R48: the guests a save given up reached are emailed by the next save or
// delete that emails anybody, above every number they were told (R47), and named
// until then. One that tells nobody leaves them named.
func TestInviteAfterAGiveUp(t *testing.T) {
	t.Parallel()
	type step struct {
		change func(*testing.T, string) string // nil: the delete
		compat bool                            // from the compatibility URL
		emails []string
		named  []string
	}
	both := []string{bob, cat}
	titledWithDora := func(t *testing.T, body string) string { return titled(inviting(t, body)) }
	for name, tc := range map[string]struct {
		given  func(*testing.T, string) string // nil: a delete
		told   []string
		named  []string
		steps  []step
		guests []string // in the end; nil: no meeting
	}{
		"moved, a guest off": {hour, []string{"update:" + bob + "," + cat + "#1"}, both,
			[]step{{withoutCat, false, []string{"cancel:" + cat + "#2", "update:" + bob + "#2"}, nil}}, []string{bob}},
		"moved, a guest on": {hour, []string{"update:" + bob + "," + cat + "#1"}, both,
			[]step{{inviting, false, []string{"update:" + bob + "," + cat + "#2", "request:" + dora + "#2"}, nil}}, []string{bob, cat, dora}},
		"moved, an alarm, then a title": {hour, []string{"update:" + bob + "," + cat + "#1"}, both,
			[]step{{alarmed, false, nil, both}, {title3, false, []string{"update:" + bob + "," + cat + "#2"}, nil}}, both},
		"moved, the same save again": {hour, []string{"update:" + bob + "," + cat + "#1"}, both,
			[]step{{hour, false, []string{"update:" + bob + "," + cat + "#2"}, nil}}, both},
		"moved, a title from the compatibility URL, then a guest off": {hour, []string{"update:" + bob + "," + cat + "#1"}, both,
			[]step{{title3, true, nil, both}, {withoutCat, false, []string{"cancel:" + cat + "#2", "update:" + bob + "#2"}, nil}}, []string{bob}},
		"moved, deleted": {hour, []string{"update:" + bob + "," + cat + "#1"}, both,
			[]step{{nil, false, []string{"cancel:" + bob + "," + cat + "#2"}, nil}}, nil},
		"a guest invited, a title": {titledWithDora, []string{"update:" + bob + "," + cat + "#0", "request:" + dora + "#0"}, []string{bob, cat, dora},
			[]step{{title3, false, []string{"cancel:" + dora + "#1", "update:" + bob + "," + cat + "#1"}, nil}}, both},
		"a guest invited, the same save again": {titledWithDora, []string{"update:" + bob + "," + cat + "#0", "request:" + dora + "#0"}, []string{bob, cat, dora},
			[]step{{titledWithDora, false, []string{"update:" + bob + "," + cat + "#1", "request:" + dora + "#1"}, nil}}, []string{bob, cat, dora}},
		"a guest invited, deleted": {titledWithDora, []string{"update:" + bob + "," + cat + "#0", "request:" + dora + "#0"}, []string{bob, cat, dora},
			[]step{{nil, false, []string{"cancel:" + bob + "," + cat + "," + dora + "#1"}, nil}}, nil},
		"a guest invited alone, another off": {inviting, []string{"request:" + dora + "#0"}, []string{dora},
			[]step{{withoutCat, false, []string{"cancel:" + cat + "," + dora + "#1"}, nil}}, []string{bob}},
		"a guest off, a title": {withoutCat, []string{"cancel:" + cat + "#0"}, []string{cat},
			[]step{{title3, false, []string{"update:" + bob + "," + cat + "#1"}, nil}}, both},
		"a guest off, off again, another on": {withoutCat, []string{"cancel:" + cat + "#0"}, []string{cat},
			[]step{{withoutCat, false, []string{"cancel:" + cat + "#1"}, nil}, {inviting, false, []string{"update:" + bob + "#1", "request:" + dora + "#1"}, nil}}, []string{bob, dora}},
		"a delete, a title": {nil, []string{"cancel:" + bob + "," + cat + "#1"}, both,
			[]step{{title3, false, []string{"update:" + bob + "," + cat + "#2"}, nil}}, both},
		"a delete, a guest on": {nil, []string{"cancel:" + bob + "," + cat + "#1"}, both,
			[]step{{inviting, false, []string{"update:" + bob + "," + cat + "#2", "request:" + dora + "#2"}, nil}}, []string{bob, cat, dora}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
			a.givenUp(t, tc.given)
			if got := a.numbered(t, 0); !slices.Equal(got, tc.told) {
				t.Fatalf("precondition: sent %v, want %v", got, tc.told)
			}
			a.wantNamed(t, tc.named...)
			for i, s := range tc.steps {
				n, url := len(a.emails()), a.url()
				if s.compat {
					url = strings.Replace(url, "/dav/"+answerID+"/", "/dav/", 1)
				}
				method, body := http.MethodDelete, ""
				if s.change != nil {
					method, body = http.MethodPut, s.change(t, unfold(a.do(t.Context(), http.MethodGet, url, nil).Body.String()))
				}
				wantAnswer(t, a.do(t.Context(), method, url, []byte(body)), http.StatusNoContent, "")
				if got := a.numbered(t, n); !slices.Equal(got, s.emails) {
					t.Errorf("step %d: sent %v, want %v", i+1, got, s.emails)
				}
				a.wantNamed(t, s.named...)
			}
			if tc.guests == nil {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want the meeting deleted", len(rows))
				}
			} else {
				a.wantGuests(t, tc.guests...)
			}
			a.wantSettled(t)
			a.wantQuietLog(t)
		})
	}
}

// An email of the next save that does not reach one of them leaves that one named,
// once.
func TestInviteAfterAGiveUpNotReached(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob, cat}})
	a.givenUp(t, hour)
	a.hook(answersTo(map[int]sendFunc{0: refused}), nil)
	wantAnswer(t, a.save(t, withoutCat(t, a.body(t))), http.StatusBadGateway, "invitation-not-sent")
	a.wantNamed(t, bob, cat)
	a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
	wantAnswer(t, a.save(t, withoutCat(t, a.body(t))), http.StatusNoContent, "")
	if got, want := a.numbered(t, 1), []string{"cancel:" + cat + "#2"}; !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	a.wantNamed(t, bob)
	a.hook(nil, nil)
	wantAnswer(t, a.save(t, title3(t, a.body(t))), http.StatusNoContent, "")
	a.wantNamed(t)
}

// One date of a series follows the same rule: moved in a save given up, it is
// told again above that with the next save of the series that emails anybody.
func TestInviteAfterAGivenUpDate(t *testing.T) {
	t.Parallel()
	moved := func(n int64) func(*testing.T, string) string {
		return func(t *testing.T, body string) string { return moving(t, body, n, 7200) }
	}
	excluded := func(t *testing.T, body string) string { return excluding(t, body, 1) }
	for name, tc := range map[string]struct {
		given  func(*testing.T, string) string
		next   func(*testing.T, string) string
		held   []string // bob, of the next save: date#SEQUENCE of its email
		dates  []int64
		number map[int64]string // the SEQUENCE of Proton's rows
	}{
		// Date 1 has a row (SEQUENCE 1), date 2 has none.
		"a date with a row, itself again": {moved(1), moved(1), []string{"REQUEST 1#3"}, []int64{1}, map[int64]string{0: "0", 1: "3"}},
		"a date with a row, another":      {moved(1), moved(2), []string{"REQUEST 0#0 1#3 2#1"}, []int64{1, 2}, map[int64]string{0: "0", 1: "3", 2: "1"}},
		// Its row is the one made for the email, which stayed without guests.
		"a date without a row, another":     {moved(2), moved(3), []string{"REQUEST 2#2", "REQUEST 3#1"}, []int64{1, 2, 3}, map[int64]string{0: "0", 1: "1", 2: "2", 3: "1"}},
		"a date deleted, the series' title": {excluded, title3, []string{"REQUEST 0#0 1#3"}, []int64{1}, map[int64]string{0: "0", 1: "3"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{seed: weekly([]int64{1}, bob)})
			a.givenUp(t, tc.given)
			a.wantShown(t, service.StageNotRecorded, bob)
			n := len(a.emails())
			wantAnswer(t, a.save(t, tc.next(t, a.body(t))), http.StatusNoContent, "")
			if got := a.got(t, bob)[n:]; !slices.Equal(got, tc.held) {
				t.Errorf("bob is told %v, want %v", got, tc.held)
			}
			for n, h := range a.wantDates(t, tc.dates, bob) {
				if got := h.value("SEQUENCE"); got != tc.number[n] {
					t.Errorf("Proton holds date %d at SEQUENCE %s, want %s", n, got, tc.number[n])
				}
			}
			a.wantSettled(t)
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health still says %+v", got)
			}
		})
	}
}

// A meeting has one save given up: a new one takes over the guests and the
// numbers of the last.
func TestInviteGivenUpAgain(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob}, seed: withDora})
	a.givenUp(t, inviting)
	a.wantNamed(t, dora)
	a.givenUp(t, hour) // tells bob, and dora that she is out, which she is
	a.wantNamed(t, bob)
	a.givenUp(t, func(t *testing.T, body string) string { return hour(t, inviting(t, body)) })
	a.wantNamed(t, bob, dora)
	n := len(a.emails())
	if len(a.runs(t).Runs) != 1 {
		t.Errorf("the journal holds %+v, want one save", a.runs(t).Runs)
	}
	wantAnswer(t, a.remove(t), http.StatusNoContent, "")
	if got, want := a.numbered(t, n), []string{"cancel:" + bob + "," + dora + "#3"}; !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	a.wantNamed(t)
}

// Ruling R49: what is done in Proton's web app ends the alert too, at the pass
// that reads it. A guest invited who is not on the meeting is named once more.
func TestInviteGivenUpEndsInTheWebApp(t *testing.T) {
	t.Parallel()
	titledWithDora := func(t *testing.T, body string) string { return titled(inviting(t, body)) }
	edit := func(change func(*testing.T, string) string) func(*testing.T, *inviteRig) {
		return func(t *testing.T, a *inviteRig) { a.webGuests(t, change(t, a.body(t))) }
	}
	for name, tc := range map[string]struct {
		given func(*testing.T, string) string
		web   func(*testing.T, *inviteRig)
		named []string // still
		said  []string // the last activity: invited, and not on the meeting
	}{
		"nothing":               {hour, func(*testing.T, *inviteRig) {}, []string{bob, cat}, nil},
		"an alarm":              {hour, edit(alarmed), []string{bob, cat}, nil},
		"the same change":       {hour, edit(hour), nil, nil},
		"another guest off":     {inviting, edit(withoutCat), []string{dora}, nil},
		"a guest reached off":   {hour, edit(withoutCat), []string{bob}, nil},
		"the guest invited":     {inviting, edit(inviting), nil, nil},
		"a title, one invited":  {titledWithDora, edit(title3), nil, []string{dora}},
		"deleted":               {hour, func(t *testing.T, a *inviteRig) { a.f.DeleteEvent(a.cal, a.held(t).id) }, nil, nil},
		"deleted, one invited":  {titledWithDora, func(t *testing.T, a *inviteRig) { a.f.DeleteEvent(a.cal, a.held(t).id) }, nil, []string{dora}},
		"calendar, one invited": {titledWithDora, func(_ *testing.T, a *inviteRig) { a.f.RemoveCalendar(a.f.Username, a.cal) }, nil, []string{dora}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
			a.givenUp(t, tc.given)
			before := len(a.answerLog(t).Activity)
			a.s.next(t, false) // reads nothing new
			if len(a.invitesShown(t)) != 1 {
				t.Fatalf("Health says %+v after a pass that read nothing", a.invitesShown(t))
			}
			tc.web(t, a)
			a.s.next(t, false)
			a.s.next(t, false)
			var shown []string
			for _, p := range a.invitesShown(t) {
				shown = append(shown, p.Guests...)
			}
			if !slices.Equal(shown, tc.named) {
				t.Errorf("Health names %v, want %v", shown, tc.named)
			}
			said := a.answerLog(t).Activity[before:]
			if tc.said == nil {
				if len(said) != 0 {
					t.Errorf("the activity says %+v, want nothing", said)
				}
			} else if len(said) != 1 || !slices.Equal(said[0].Guests, tc.said) || !strings.Contains(said[0].Detail, "were invited and are not on the meeting") {
				t.Errorf("the activity says %+v, want that %v were invited and are not on the meeting", said, tc.said)
			}
			if tc.named == nil {
				a.wantSettled(t)
			}
			a.wantQuietLog(t)
		})
	}
}

// The cache could not store a write that landed: the guest its email missed is
// not taken for told by the pass that reads it.
func TestNotToldWhenTheCacheFails(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
	a.stop(t)
	a.reopen(t)
	a.svc.UnpacedCalls()
	a.wire()
	var mu sync.Mutex
	broken := true
	a.svc.SetWriteFault(func(stage string) error {
		mu.Lock()
		defer mu.Unlock()
		if stage == "store" && broken {
			return errDisk
		}
		return nil
	})
	a.run(t)
	a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
	wantAnswer(t, a.save(t, hourLater(t, dropping(t, a.body(t), cat))), http.StatusNoContent, "")
	a.hook(nil, nil)
	mu.Lock()
	broken = false
	mu.Unlock()
	for range 2 {
		a.s.next(t, false)
		if got := a.untold(t); !slices.Equal(got, []string{bob}) {
			t.Errorf("not told %v, want bob still", got)
		}
	}
	a.webGuests(t, strings.ReplaceAll(titled(a.body(t)), ";SCHEDULE-STATUS=5.1", ""))
	a.s.next(t, false)
	if got := a.untold(t); len(got) != 0 {
		t.Errorf("not told %v once the web app told them", got)
	}
}

// What the guests saw is recorded with the version of its digest: one of another
// version is not known, and is no change.
func TestNotToldSeenByAnotherVersion(t *testing.T) {
	t.Parallel()
	a := missed(t)
	seen := a.runs(t).NotTold[0].Seen
	if !strings.HasPrefix(seen, "1 ") {
		t.Errorf("recorded %q, want its version first", seen)
	}
	a.record(t, func(l *store.InviteLog) { l.NotTold[0].Seen = "series 0123" })
	a.s.next(t, false)
	if got := a.untold(t); !slices.Equal(got, []string{bob}) {
		t.Fatalf("not told %v, want bob still", got)
	}
	if got := a.runs(t).NotTold[0].Seen; got != seen {
		t.Errorf("recorded %q, want %q again", got, seen)
	}
}

// A guest invited by a save given up, then added under another spelling of their
// address: one guest, who holds what Proton does, so nothing is left to alert of or
// to tell them.
func TestInviteGivenUpGuestRespelt(t *testing.T) {
	t.Parallel()
	const eve, respelt = "eve.d@gmail.com", "eved@gmail.com"
	adds := func(email string) func(*testing.T, string) string {
		return func(_ *testing.T, body string) string { return adding(body, sent(email)) }
	}
	for name, tc := range map[string]struct {
		again func(*testing.T, *inviteRig)
		sent  []string // by the next save that emails a guest
	}{
		"added again": {
			func(t *testing.T, a *inviteRig) {
				n := len(a.emails())
				wantAnswer(t, a.save(t, adds(respelt)(t, a.body(t))), http.StatusNoContent, "")
				if got, want := a.numbered(t, n), []string{"update:" + bob + "," + cat + "#1", "request:" + respelt + "#1"}; !slices.Equal(got, want) {
					t.Errorf("sent %v, want %v", got, want)
				}
			},
			[]string{"request:" + dora + "#1"},
		},
		"added in the web app": {
			func(t *testing.T, a *inviteRig) {
				a.webGuests(t, adds(respelt)(t, a.body(t)))
				a.s.next(t, false)
			},
			nil,
		},
		"added again, given up again": {
			func(t *testing.T, a *inviteRig) {
				a.givenUp(t, adds(respelt))
				a.wantShown(t, service.StageNotRecorded, bob, cat, respelt)
				n := len(a.emails())
				wantAnswer(t, a.remove(t), http.StatusNoContent, "")
				if got, want := a.numbered(t, n), []string{"cancel:" + bob + "," + cat + "," + respelt + "#2"}; !slices.Equal(got, want) {
					t.Errorf("sent %v, want %v", got, want)
				}
			},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora, start: base + 30*24*3600})
			a.givenUp(t, adds(eve))
			a.wantShown(t, service.StageNotRecorded, eve)
			tc.again(t, a)
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health still says %+v", got)
			}
			if tc.sent == nil {
				return
			}
			n := len(a.emails())
			wantAnswer(t, a.save(t, inviting(t, a.body(t))), http.StatusNoContent, "")
			if got := a.numbered(t, n); !slices.Equal(got, tc.sent) {
				t.Errorf("sent %v, want %v: %s knows it all", got, tc.sent, respelt)
			}
		})
	}
}

// The email whose outcome is never known, in a save given up for it: the guests who
// may hold it are named as such, and emailed by the next save that emails anybody,
// or cancelled, above what they may have been told.
func TestInviteAfterAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	both := []string{bob, cat}
	titledWithDora := func(t *testing.T, body string) string { return titled(inviting(t, body)) }
	type step struct {
		change func(*testing.T, string) string // nil: the delete
		emails []string
		named  []string
	}
	for name, tc := range map[string]struct {
		given  func(*testing.T, string) string
		nth    int // the email whose outcome is not known, after those that left
		status int
		named  []string
		steps  []step
	}{
		"moved, a title": {hour, 0, http.StatusGatewayTimeout, both, []step{{title3, []string{"update:" + bob + "," + cat + "#2"}, nil}}},
		"moved, an alarm, a guest off": {hour, 0, http.StatusGatewayTimeout, both, []step{
			{alarmed, nil, both}, {withoutCat, []string{"cancel:" + cat + "#2", "update:" + bob + "#2"}, nil}}},
		"moved, deleted": {hour, 0, http.StatusGatewayTimeout, both, []step{{nil, []string{"cancel:" + bob + "," + cat + "#2"}, nil}}},
		"a guest invited, a title": {inviting, 0, http.StatusGatewayTimeout, []string{dora}, []step{
			{title3, []string{"cancel:" + dora + "#1", "update:" + bob + "," + cat + "#1"}, nil}}},
		"a guest invited, deleted": {inviting, 0, http.StatusGatewayTimeout, []string{dora}, []step{
			{nil, []string{"cancel:" + bob + "," + cat + "," + dora + "#1"}, nil}}},
		"a guest off, the same again": {withoutCat, 0, http.StatusGatewayTimeout, []string{cat}, []step{{withoutCat, []string{"cancel:" + cat + "#1"}, nil}}},
		// Proton holds the save: only the guest of the last email is in doubt.
		"written, the invitation in doubt, a guest off": {titledWithDora, 1, http.StatusNoContent, []string{dora}, []step{
			{alarmed, nil, []string{dora}}, {withoutCat, []string{"cancel:" + cat + "#0", "update:" + dora + "#0"}, nil}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: both, seed: withDora, start: base + 30*24*3600})
			body := tc.given(t, a.body(t))
			a.hook(answersTo(map[int]sendFunc{tc.nth: lost}), func(req *http.Request) (*http.Response, error) {
				if isDraftRead(req) {
					return protonSays(req, http.StatusInternalServerError, 0), nil
				}
				return nil, nil
			})
			if rec := a.save(t, body); rec.Code != tc.status {
				t.Fatalf("answered %d, want %d", rec.Code, tc.status)
			}
			a.waited(t, 0)
			a.hook(nil, nil)
			a.wantShown(t, service.StageOutcomeUnknown, tc.named...)
			for i, s := range tc.steps {
				n := len(a.emails())
				if s.change == nil {
					wantAnswer(t, a.remove(t), http.StatusNoContent, "")
				} else {
					wantAnswer(t, a.save(t, s.change(t, a.body(t))), http.StatusNoContent, "")
				}
				if got := a.numbered(t, n); !slices.Equal(got, s.emails) {
					t.Errorf("step %d: sent %v, want %v", i+1, got, s.emails)
				}
				if s.named == nil {
					a.wantNamed(t) // each holds what Proton does, or a CANCEL
				} else {
					a.wantShown(t, service.StageOutcomeUnknown, s.named...)
				}
			}
		})
	}
}

// The next email of the guest a save given up invited goes to them under the
// spelling Proton holds: a CANCEL to it is theirs, and nothing says that nobody told
// them.
func TestInviteGivenUpGuestRespeltIsCancelled(t *testing.T) {
	t.Parallel()
	const eve, respelt = "eve.d@gmail.com", "eved@gmail.com"
	for name, tc := range map[string]struct {
		tell func(*testing.T, *inviteRig)
		sent []string
	}{
		"the meeting deleted": {
			func(t *testing.T, a *inviteRig) { wantAnswer(t, a.remove(t), http.StatusNoContent, "") },
			[]string{"cancel:" + bob + "," + cat + "," + respelt + "#1"},
		},
		"taken off": { // as the calendar app, which never saw them, saves it
			func(t *testing.T, a *inviteRig) {
				wantAnswer(t, a.save(t, a.body(t)), http.StatusNoContent, "")
			},
			[]string{"cancel:" + respelt + "#1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora, start: base + 30*24*3600})
			a.givenUp(t, func(_ *testing.T, body string) string { return adding(body, sent(eve)) })
			a.webGuests(t, adding(a.body(t), sent(respelt)))
			n, before := len(a.emails()), len(a.answerLog(t).Activity)
			tc.tell(t, a)
			if got := a.numbered(t, n); !slices.Equal(got, tc.sent) {
				t.Errorf("sent %v, want %v", got, tc.sent)
			}
			for _, e := range a.answerLog(t).Activity[before:] {
				if e.Kind != store.ActivityCancellationSent {
					t.Errorf("the activity says %s of %v: %q, want the cancellation alone", e.Kind, e.Guests, e.Detail)
				}
			}
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health still says %+v", got)
			}
		})
	}
}
