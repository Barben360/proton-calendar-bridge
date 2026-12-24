package service_test

// A meeting changed in Proton between the emails of a save and its write: which of
// the two its guests end up with, Proton holds, and the activity says so.

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

const (
	replaced = "proton-change-replaced"
	overtook = "invitation-not-recorded"
)

// saidSince are the activity's entries from the nth on, "kind guests" each.
func (a *inviteRig) saidSince(t *testing.T, n int) []string {
	t.Helper()
	var out []string
	for _, e := range a.answerLog(t).Activity[n:] {
		if e.Detail == "" {
			t.Errorf("%s without a detail", e.Kind)
		}
		out = append(out, strings.TrimSpace(string(e.Kind)+" "+strings.Join(e.Guests, ",")))
	}
	return out
}

func mine(_ *testing.T, body string) string {
	return strings.Replace(body, "SUMMARY:Planning", "SUMMARY:Planning, mine", 1)
}

func fourLater(t *testing.T, body string) string {
	return hourLater(t, hourLater(t, hourLater(t, hourLater(t, body))))
}

type change = func(*testing.T, string) string

func both(changes ...change) change {
	return func(t *testing.T, body string) string {
		for _, c := range changes {
			body = c(t, body)
		}
		return body
	}
}

// The write of a save whose emails left, made after a change by hand in Proton: a
// change as new as what the guests were told, or newer, stays, and an older one is
// replaced. A change they do not see counts for nothing.
func TestInviteRetriedWriteOverWebEdit(t *testing.T) {
	t.Parallel()
	invitesDan := func(_ *testing.T, body string) string { return adding(body, sent(dan)) }
	retitles := func(_ *testing.T, body string) string { return titled(body) }
	for name, tc := range map[string]struct {
		save, web change
		landed    bool // the write's answer alone was lost
		title     string
		start     int64
		seq       string
		guests    []string
		said      []string // once the write is settled
		next      string   // the emails of the next save, a title
	}{
		"moved, a title in Proton: older": {
			save: both(retitles, hour), web: mine,
			title: "Planning v2", start: base + 3600, seq: "1", guests: []string{bob, cat},
			said: []string{replaced}, next: "update:bob,cat#1",
		},
		"moved, moved in Proton: as new": {
			save: both(retitles, hour), web: fourLater,
			title: "Planning", start: base + 4*3600, seq: "1", guests: []string{bob, cat},
			said: []string{overtook}, next: "update:bob,cat#2",
		},
		"a title, a title in Proton: as new": {
			save: retitles, web: mine,
			title: "Planning, mine", start: base, seq: "0", guests: []string{bob, cat},
			said: []string{overtook}, next: "update:bob,cat#1",
		},
		"a title, moved in Proton: newer": {
			save: retitles, web: hour,
			title: "Planning", start: base + 3600, seq: "1", guests: []string{bob, cat},
			said: []string{overtook}, next: "update:bob,cat#1",
		},
		"a title, an alarm in Proton": {
			save: retitles, web: alarmed,
			title: "Planning v2", start: base, seq: "0", guests: []string{bob, cat},
			next: "update:bob,cat#0",
		},
		"dora added and moved, moved in Proton": {
			save: both(inviting, hour), web: fourLater,
			title: "Planning", start: base + 4*3600, seq: "1", guests: []string{bob, cat},
			said: []string{overtook + " " + dora}, next: "update:bob,cat#2",
		},
		"moved, dan added in Proton: older": {
			save: hour, web: invitesDan,
			title: "Planning", start: base + 3600, seq: "1", guests: []string{bob, cat},
			said: []string{replaced + " " + dan}, next: "update:bob,cat#1",
		},
		"a title, dan added in Proton: as new": {
			save: retitles, web: invitesDan,
			title: "Planning", start: base, seq: "0", guests: []string{bob, cat, dan},
			said: []string{overtook}, next: "update:bob,cat,dan#1",
		},
		"cat taken off, a title in Proton: bob was told nothing by pcb": {
			save: withoutCat, web: mine,
			title: "Planning, mine", start: base, seq: "0", guests: []string{bob, cat},
			said: []string{overtook}, next: "update:bob,cat#1",
		},
		"written, its answer lost, then nothing": {
			save: both(inviting, hour), landed: true,
			title: "Planning", start: base + 3600, seq: "1", guests: []string{bob, cat, dora},
			next: "update:bob,cat,dora#1",
		},
		"written, its answer lost, then a title in Proton": {
			save: hour, web: mine, landed: true,
			title: "Planning, mine", start: base + 3600, seq: "1", guests: []string{bob, cat},
			said: []string{overtook}, next: "update:bob,cat#2",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora, start: 0})
			a.hook(nil, a.failingSync(0, false))
			if tc.landed {
				a.landsUnseen()
			}
			wantAnswer(t, a.save(t, tc.save(t, a.body(t))), http.StatusNoContent, "")
			d := a.rests(t)
			if a.hook(nil, nil); d == 0 {
				t.Fatal("precondition: the save is over, want its write to make again")
			}
			n, said := len(a.emails()), len(a.answerLog(t).Activity)
			if tc.web != nil {
				a.webGuests(t, tc.web(t, a.webBody(t)))
			}
			if d = a.later(t, d); d != 0 {
				t.Errorf("the worker waits %s, want the save over", d)
			}
			a.wantSettled(t)
			h := a.wantGuests(t, tc.guests...)
			if h.value("SUMMARY") != tc.title || h.value("DTSTART") != stamp(tc.start) || h.value("SEQUENCE") != tc.seq {
				t.Errorf("Proton holds %q at %s, SEQUENCE %s; want %q at %s, %s", h.value("SUMMARY"), h.value("DTSTART"), h.value("SEQUENCE"),
					tc.title, stamp(tc.start), tc.seq)
			}
			if got := a.emails(); len(got) != n {
				t.Errorf("sent %v more, want nothing", got[n:])
			}
			if got := a.saidSince(t, said); !slices.Equal(got, tc.said) {
				t.Errorf("the activity says %v (%q), want %v", got, a.lastDetail(t), tc.said)
			}
			if got := a.invitesShown(t); len(got) != 0 {
				t.Errorf("Health says %+v, want nothing", got)
			}
			if got := a.untold(t); len(got) != 0 {
				t.Errorf("not told %v, want nobody", got)
			}
			wantAnswer(t, a.save(t, title3(t, a.body(t))), http.StatusNoContent, "")
			want := strings.NewReplacer("bob", bob, "cat", cat, "dan", dan, "dora", dora).Replace(tc.next)
			if got := a.numbered(t, n); !slices.Equal(got, []string{want}) {
				t.Errorf("the next save sent %v, want %s", got, want)
			}
		})
	}
}

// landsUnseen has Proton apply the next write of the meeting and answer nothing more.
func (a *inviteRig) landsUnseen() {
	var mu sync.Mutex
	lands, down := a.failingSync(0, true), false
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return nil, errReset
		}
		down = a.isSync(req)
		return lands(req)
	})
}

// webBody is the meeting as Proton holds it, for a change made there: as the
// calendar app is served it once a pass has read it.
func (a *inviteRig) webBody(t *testing.T) string {
	t.Helper()
	h := a.held(t)
	body := a.body(t)
	for _, name := range []string{"DTSTART", "DTEND", "SUMMARY", "SEQUENCE"} {
		body = strings.Replace(body, "\r\n"+name+":"+line(body, name)+"\r\n", "\r\n"+name+":"+h.value(name)+"\r\n", 1)
	}
	return body
}

// A delete that waits, and the meeting is changed in Proton: one as new as the
// cancellation stays, and an older one is deleted with the rest.
func TestInviteRetriedDeleteOverWebEdit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		web  change
		kept bool
		said []string
	}{
		"moved there":     {fourLater, true, []string{overtook}},
		"a title there":   {mine, false, []string{replaced}},
		"an alarm there":  {alarmed, false, nil},
		"dan added there": {func(_ *testing.T, body string) string { return adding(body, sent(dan)) }, false, []string{replaced + " " + dan}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
			body := a.body(t)
			a.hook(nil, a.failingSync(0, false))
			wantAnswer(t, a.remove(t), http.StatusNoContent, "")
			d := a.rests(t)
			said := len(a.answerLog(t).Activity)
			a.webGuests(t, tc.web(t, body))
			if d = a.later(t, d); d != 0 {
				t.Errorf("the worker waits %s, want the delete over", d)
			}
			a.wantSettled(t)
			if got := a.saidSince(t, said); !slices.Equal(got, tc.said) {
				t.Errorf("the activity says %v, want %v", got, tc.said)
			}
			if got := a.numbered(t, 0); !slices.Equal(got, []string{"cancel:" + bob + "," + cat + "#1"}) {
				t.Errorf("sent %v, want the one cancellation", got)
			}
			if !tc.kept {
				if rows := a.proton(t, meetUID); len(rows) != 0 {
					t.Errorf("Proton holds %d rows, want none", len(rows))
				}
				return
			}
			if h := a.wantGuests(t, bob, cat); h.value("DTSTART") != stamp(base+4*3600) {
				t.Errorf("Proton holds the meeting at %s, want the change made there", h.value("DTSTART"))
			}
			wantAnswer(t, a.save(t, titled(a.body(t))), http.StatusNoContent, "")
			if got := a.numbered(t, 1); !slices.Equal(got, []string{"update:" + bob + "," + cat + "#2"}) {
				t.Errorf("the next save sent %v, want an update above the cancellation's 1", got)
			}
		})
	}
}

// The email leaves on a Friday and the laptop closes before the write. On Sunday
// the meeting is moved in the web app, which tells its guests. On Monday pcb wakes.
func TestInviteLaptopAsleepOverAChange(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob, cat}, start: base + 30*24*3600})
	body := a.body(t)
	a.hanging(anyRequest)
	wantAnswer(t, a.save(t, hourLater(t, body)), http.StatusNoContent, "")
	a.rests(t)
	a.hook(nil, nil)
	a.webGuests(t, fourLater(t, body))
	if d := a.later(t, 60*time.Hour); d != 0 {
		t.Errorf("the worker waits %s, want the save over", d)
	}
	a.wantSettled(t)
	if h := a.wantGuests(t, bob, cat); h.value("DTSTART") != stamp(base+30*24*3600+4*3600) {
		t.Errorf("Proton holds the meeting at %s, want where the web app moved it", h.value("DTSTART"))
	}
	if got := a.emails(); len(got) != 1 {
		t.Errorf("sent %v, want one email", got)
	}
	a.wantActivity(t, "update-sent "+bob+","+cat, overtook, overtook)
	if got := a.lastDetail(t); !strings.Contains(got, "changed in Proton since") {
		t.Errorf("the activity ends with %q, want that the meeting was changed in Proton since", got)
	}
	if got := a.invitesShown(t); len(got) != 0 {
		t.Errorf("Health says %+v, want nothing", got)
	}
}

// The change comes while the save itself is under way, between its email and its
// write: the same rule, but for a row that had no guests in Proton, new or not. Its
// edit there told nobody, and never wins.
func TestInviteChangedDuringTheSave(t *testing.T) {
	t.Parallel()
	const own, respelt = "my.self@gmail.com", "myself@gmail.com"
	for name, tc := range map[string]struct {
		guests []string
		save   func(*testing.T, *inviteRig) string
		web    func(*testing.T, *inviteRig)
		code   int
		title  string
		start  int64
		on     []string
		said   []string
	}{
		"moved, moved there": {
			[]string{bob}, func(t *testing.T, a *inviteRig) string { return hourLater(t, a.body(t)) },
			func(t *testing.T, a *inviteRig) { a.webGuests(t, fourLater(t, a.body(t))) },
			http.StatusNoContent, "Planning", base + 4*3600, []string{bob}, []string{"update-sent " + bob, overtook},
		},
		"moved, a title there": {
			[]string{bob}, func(t *testing.T, a *inviteRig) string { return hourLater(t, a.body(t)) },
			func(t *testing.T, a *inviteRig) { a.webGuests(t, mine(t, a.body(t))) },
			http.StatusNoContent, "Planning", base + 3600, []string{bob}, []string{"update-sent " + bob, replaced},
		},
		"new, a title there": {
			nil, func(*testing.T, *inviteRig) string { return newMeeting(bob) },
			func(t *testing.T, a *inviteRig) { a.webTitle(t) },
			http.StatusCreated, "Planning", 0, []string{bob}, []string{"invitation-sent " + bob, replaced},
		},
		"bob added, a title there": {
			nil, func(t *testing.T, a *inviteRig) string {
				a.webPut(t, meetUID, []byte(newMeeting()))
				return newMeeting(bob)
			},
			func(t *testing.T, a *inviteRig) { a.webTitle(t) },
			http.StatusNoContent, "Planning", 0, []string{bob}, []string{"invitation-sent " + bob, replaced},
		},
		"bob added to the account alone, respelt, a title there": {
			[]string{respelt}, func(_ *testing.T, a *inviteRig) string { return adding(a.body(t), sent(bob)) },
			func(t *testing.T, a *inviteRig) { a.webPut(t, meetUID, []byte(mine(t, a.body(t)))) },
			http.StatusNoContent, "Planning", base, []string{respelt, bob}, []string{"invitation-sent " + bob, replaced},
		},
		"a title, bob taken off there: he was told so": {
			[]string{bob}, func(t *testing.T, a *inviteRig) string { return titled(a.body(t)) },
			func(t *testing.T, a *inviteRig) { a.webGuests(t, dropping(t, a.body(t), bob)) },
			http.StatusNoContent, "Planning", base, nil, []string{"update-sent " + bob, overtook},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: tc.guests, seed: func(f *protontest.Fake, _ string) { f.AddAddress(f.Username, own) }})
			body := tc.save(t, a)
			a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				res, err := send()
				tc.web(t, a)
				return res, err
			}, nil)
			wantAnswer(t, a.save(t, body), tc.code, "")
			a.wantSettled(t)
			h := a.wantGuests(t, tc.on...)
			if h.value("SUMMARY") != tc.title || tc.start != 0 && h.value("DTSTART") != stamp(tc.start) {
				t.Errorf("Proton holds %q at %s, want %q at %s", h.value("SUMMARY"), h.value("DTSTART"), tc.title, stamp(tc.start))
			}
			var said []string
			for _, e := range a.answerLog(t).Activity {
				said = append(said, strings.TrimSpace(string(e.Kind)+" "+strings.Join(e.Guests, ",")))
			}
			if !slices.Equal(said, tc.said) {
				t.Errorf("the activity says %v, want %v", said, tc.said)
			}
		})
	}
}

// The guest whom the save's email did not reach was told since, in Proton, of what
// it holds; and the one another email invited is not on it.
func TestInviteNotToldThenChangedInProton(t *testing.T) {
	t.Parallel()
	a := looping(t, inviteOptions{guests: []string{bob, cat}, seed: withDora})
	mail, sync := answersTo(map[int]sendFunc{1: refused}), a.failingSync(0, false)
	a.hook(mail, sync)
	body := a.body(t)
	wantAnswer(t, a.save(t, adding(hourLater(t, dropping(t, body, cat)), sent(dora))), http.StatusNoContent, "")
	d := a.rests(t)
	a.hook(nil, nil)
	if got := a.untold(t); !slices.Equal(got, []string{bob}) {
		t.Fatalf("precondition: not told %v, want bob", got)
	}
	a.webGuests(t, fourLater(t, body))
	if d = a.later(t, d); d != 0 {
		t.Errorf("the worker waits %s, want the save over", d)
	}
	a.wantSettled(t)
	a.wantGuests(t, bob, cat)
	if got := a.untold(t); len(got) != 0 {
		t.Errorf("not told %v, want nobody", got)
	}
	if got := a.body(t); strings.Contains(got, "SCHEDULE-STATUS") {
		t.Errorf("bob is still served as not told:\n%s", got)
	}
	log := a.answerLog(t).Activity
	if e := log[len(log)-1]; string(e.Kind) != overtook || !slices.Equal(e.Guests, []string{dora}) {
		t.Errorf("the activity ends with %s %v, want %s %s", e.Kind, e.Guests, overtook, dora)
	}
}

// Of a series, one date or the series itself changed in Proton as new as what the
// guests were told of it stops the whole write; pcb telling nothing of it, it is.
func TestInviteDateEditedMeanwhile(t *testing.T) {
	t.Parallel()
	title := func(n int64) change {
		return func(t *testing.T, body string) string {
			old := vevent(t, body, n)
			return strings.Replace(body, old, strings.Replace(old, "SUMMARY:Planning", "SUMMARY:Planning, mine", 1), 1)
		}
	}
	moves := func(n, dur int64) change {
		return func(t *testing.T, body string) string { return moving(t, body, n, dur) }
	}
	without := func(n int64) change {
		return func(t *testing.T, body string) string { return excluding(t, body, n) }
	}
	for name, tc := range map[string]struct {
		save, web change // web nil: the write landed already, its answer lost
		// Proton in the end: each date's start after its place, by date, and the
		// excluded ones.
		dates   map[int64]int64
		exdate  string
		renamed bool // the change made there is still in it
		said    []string
	}{
		"the date moved, its title there: older":   {moves(1, 7200), title(1), map[int64]int64{1: 7200, 2: 3600}, "", false, []string{replaced}},
		"the date moved, moved there: as new":      {moves(1, 7200), moves(1, 1800), map[int64]int64{1: 1800, 2: 3600}, "", false, []string{overtook}},
		"the date moved, another's title there":    {moves(1, 7200), title(2), map[int64]int64{1: 3600, 2: 3600}, "", true, []string{overtook}},
		"the date moved, the series' title there":  {moves(1, 7200), title(0), map[int64]int64{1: 3600, 2: 3600}, "", true, []string{overtook}},
		"the date moved, another cancelled there":  {moves(1, 7200), without(3), map[int64]int64{1: 3600, 2: 3600}, stamp(base + 3*week), false, []string{overtook}},
		"the date moved, another deleted there":    {moves(1, 7200), without(2), map[int64]int64{1: 3600}, stamp(base + 2*week), false, []string{overtook}},
		"the date cancelled, moved there: as new":  {without(1), moves(1, 1800), map[int64]int64{1: 1800, 2: 3600}, "", false, []string{overtook}},
		"the date cancelled, its title there":      {without(1), title(1), map[int64]int64{2: 3600}, stamp(base + week), false, []string{replaced}},
		"the series renamed, a date's title there": {title(0), title(1), map[int64]int64{1: 3600, 2: 3600}, "", true, []string{overtook}},
		"the date moved, landed already":           {moves(1, 7200), nil, map[int64]int64{1: 7200, 2: 3600}, "", false, nil},
		"the date cancelled, landed already":       {without(1), nil, map[int64]int64{2: 3600}, stamp(base + week), false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newSeriesRig(t, []int64{1, 2}, bob)
			before := a.body(t)
			a.hook(nil, a.failingSync(0, false))
			if tc.web == nil {
				a.landsUnseen()
			}
			wantAnswer(t, a.save(t, tc.save(t, before)), http.StatusNoContent, "")
			a.hook(nil, nil)
			a.wantRun(t, store.InviteStepTold)
			said, sent := len(a.answerLog(t).Activity), len(a.emails())
			if tc.web != nil {
				a.clk.advance(time.Second)
				a.webPut(t, meetUID, []byte(tc.web(t, before)))
			}
			if err := a.takeUp(t); err != nil {
				t.Fatal(err)
			}
			a.wantSettled(t)
			rows := a.rows(t)
			if len(rows) != 1+len(tc.dates) {
				t.Errorf("Proton holds %d rows, want the series and %d dates", len(rows), len(tc.dates))
			}
			for n, at := range tc.dates {
				if got, want := rows[n].value("DTSTART"), stamp(base+n*week+at); got != want {
					t.Errorf("Proton holds date %d at %s, want %s", n, got, want)
				}
			}
			if got := rows[0].value("EXDATE"); got != tc.exdate {
				t.Errorf("Proton excludes %q, want %q", got, tc.exdate)
			}
			renamed := false
			for _, h := range rows {
				renamed = renamed || h.value("SUMMARY") == "Planning, mine"
			}
			if renamed != tc.renamed {
				t.Errorf("the title given in Proton is in it: %t, want %t", renamed, tc.renamed)
			}
			if got := a.saidSince(t, said); !slices.Equal(got, tc.said) {
				t.Errorf("the activity says %v (%q), want %v", got, a.lastDetail(t), tc.said)
			}
			if got := a.emails(); len(got) != sent {
				t.Errorf("sent %v more, want nothing", got[sent:])
			}
		})
	}
}

// The row of a new date is made without its guests, for their email to name it. An
// edit of it in Proton before they are on it tells nobody, so it never wins, not at
// a higher SEQUENCE either: the guests have the save's version.
func TestInviteNewDateEditedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		dur int64  // the date's move there
		seq string // its SEQUENCE there
	}{
		"its title":                {7200, "1"},
		"moved, a higher SEQUENCE": {5400, "7"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newSeriesRig(t, nil, bob)
			before := a.body(t)
			web := moving(t, before, 1, tc.dur)
			date := vevent(t, web, 1)
			edited := strings.Replace(date, "SUMMARY:Planning", "SUMMARY:Mine now", 1)
			edited = strings.Replace(edited, "SEQUENCE:0", "SEQUENCE:"+tc.seq, 1)
			for _, l := range strings.Split(date, "\r\n") {
				if strings.HasPrefix(l, "ATTENDEE") && strings.HasSuffix(l, ":mailto:"+bob) {
					edited = strings.Replace(edited, l+"\r\n", "", 1)
				}
			}
			web = strings.Replace(web, date, edited, 1)
			a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
				res, err := send()
				if h := a.rows(t)[1]; slices.Contains(h.guests(), bob) {
					t.Errorf("precondition: the date has the guests %v before the write", h.guests())
				}
				a.webPut(t, meetUID, []byte(web))
				if h := a.rows(t)[1]; h.value("SUMMARY") != "Mine now" || h.value("SEQUENCE") != tc.seq {
					t.Errorf("precondition: Proton holds the date as %q at SEQUENCE %s", h.value("SUMMARY"), h.value("SEQUENCE"))
				}
				return res, err
			}, nil)
			wantAnswer(t, a.save(t, moving(t, before, 1, 7200)), http.StatusNoContent, "")
			a.wantSettled(t)
			h := a.wantDates(t, []int64{1}, bob)[1]
			if h.value("SUMMARY") != "Planning" || h.value("DTSTART") != stamp(base+week+7200) {
				t.Errorf("Proton holds the date %q at %s, want pcb's version", h.value("SUMMARY"), h.value("DTSTART"))
			}
			if got, want := a.saidSince(t, 1), []string{replaced}; !slices.Equal(got, want) {
				t.Errorf("the activity says %v (%q), want %v", got, a.lastDetail(t), want)
			}
			if got := a.emails(); len(got) != 1 {
				t.Errorf("sent %v, want one email", got)
			}
		})
	}
}

// An email sent when its save is taken up says when the save was made, not when it
// left: a calendar that got a newer one from Proton since, at the same SEQUENCE,
// keeps that one.
func TestInviteEmailSentLaterKeepsItsTime(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{seed: withDora, guests: []string{bob, cat}, start: base + 30*24*3600})
	saved := stamp(a.clk.Now().Unix())
	a.dies(t, adding(titled(dropping(t, a.body(t), bob)), sent(dora)), 1, isDraft)
	a.clk.advance(2 * time.Hour)
	a.webGuests(t, mine(t, a.body(t)))
	if err := a.takeUp(t); err != nil {
		t.Fatal(err)
	}
	a.wantSettled(t)
	if got, want := a.emails(), []string{"cancel:" + bob, "update:" + cat, "request:" + dora}; !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	for i, to := range []string{bob, cat, dora} {
		if _, evs := a.icsOf(t, i, to); len(evs) != 1 || line(evs[0], "DTSTAMP") != saved {
			t.Errorf("the email to %s says %v, want DTSTAMP %s, the time of the save", to, evs, saved)
		}
	}
	if h := a.held(t); h.value("SUMMARY") != "Planning, mine" {
		t.Errorf("Proton holds %q, want the change made there", h.value("SUMMARY"))
	}
}
