package service_test

// The invitations forwarded from an alias end to end: emails in the fake's
// mailbox, read by the passes of a running Serve, its clock the test's.
// Every outcome is read where it shows: the rows at Proton, the next CalDAV
// GET, aliases.sealed, the activity and the calls made.

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

const (
	aliasAddr      = "guest@alias.example.org"
	aliasReverse   = "reverse@simplelogin.example.org"
	aliasOrganizer = "organizer@example.org"
	aliasUID       = "kickoff@example.org"
)

// aliasDay is the first day of the test's events, three days after t0.
var aliasDay = time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)

// aliasRig is a rig with the aliases switch on. Its calls are not paced.
type aliasRig struct {
	*answerRig
	sent int // invitations made: the minutes of their DTSTAMPs
}

// newAliasRig starts Serve after setup, which may add calendars, emails and
// hooks, and waits for its first pass.
func newAliasRig(t *testing.T, fo protontest.Options, setup func(a *aliasRig)) *aliasRig {
	t.Helper()
	a := &aliasRig{answerRig: &answerRig{rig: newRig(t, fo, nil), guest: aliasGuest(aliasUID)}}
	a.f.SetDefaultCalendar(a.f.Username, a.cal)
	a.pc = api.New(a.f.Session(t, a.f.Username), api.Options{BaseURL: a.f.URL, Limiter: rate.NewLimiter(rate.Inf, 1)})
	a.wire()
	a.signIn(t)
	a.setSwitch(t, true)
	if setup != nil {
		setup(a)
	}
	a.run(t)
	return a
}

// aliasGuest is the alias on the event uid, added from an email.
func aliasGuest(uid string) guest {
	token := sha1.Sum([]byte(uid + aliasAddr))
	return guest{uid, hex.EncodeToString(token[:]), func(partstat string) string { return "PARTSTAT=" + partstat + ";RSVP=TRUE:mailto:" + aliasAddr }}
}

func (a *aliasRig) wire() {
	a.answerRig.wire()
	a.svc.UnpacedCalls()
}

func (a *aliasRig) restart(t *testing.T) {
	t.Helper()
	a.reopen(t)
	a.hook(nil, nil)
	a.mu.Lock()
	a.writes = nil
	a.mu.Unlock()
	a.wire()
	a.run(t)
}

func (a *aliasRig) setSwitch(t *testing.T, on bool) {
	t.Helper()
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Aliases = on; return nil }); err != nil {
		t.Fatal(err)
	}
}

// pass lets d go by, then waits for the next pass, which must get through.
func (a *aliasRig) pass(t *testing.T, d time.Duration) {
	t.Helper()
	a.clk.advance(d)
	a.s.next(t, false)
}

// invite is a calendar file to forward. Its DTSTAMP grows with each one made.
type invite struct {
	uid, title, method string
	start              time.Time // default aliasDay; half an hour long
	rule               string
	rid                time.Time // a date's RECURRENCE-ID; zero: the series or a single event
	seq                int
	extra              []string
}

func icsTime(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

func (a *aliasRig) ics(i invite) string {
	a.sent++
	if i.uid == "" {
		i.uid = aliasUID
	}
	if i.method == "" {
		i.method = "REQUEST"
	}
	if i.start.IsZero() {
		i.start = aliasDay
	}
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//test//EN", "METHOD:" + i.method, "BEGIN:VEVENT",
		"UID:" + i.uid, "DTSTAMP:" + icsTime(t0.Add(time.Duration(a.sent)*time.Minute)),
		"DTSTART:" + icsTime(i.start), "DTEND:" + icsTime(i.start.Add(30*time.Minute)), "SUMMARY:" + i.title, fmt.Sprintf("SEQUENCE:%d", i.seq),
		"ORGANIZER;CN=Organizer:mailto:" + aliasOrganizer, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + aliasOrganizer, "ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + aliasAddr}
	if i.rule != "" {
		lines = append(lines, "RRULE:"+i.rule)
	}
	if !i.rid.IsZero() {
		lines = append(lines, "RECURRENCE-ID:"+icsTime(i.rid))
	}
	status := "STATUS:CONFIRMED"
	if i.method == "CANCEL" {
		status = "STATUS:CANCELLED"
	}
	lines = append(append(lines, status), i.extra...)
	return strings.Join(append(lines, "END:VEVENT", "END:VCALENDAR"), "\r\n") + "\r\n"
}

// mail delivers i now, from the organizer, and returns its message ID.
func (a *aliasRig) mail(i invite) string { return a.mailAt(i, time.Time{}) }

func (a *aliasRig) mailAt(i invite, at time.Time) string {
	return a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: aliasReverse, Sender: aliasOrganizer,
		Subject: "Invitation: " + i.title, ICS: a.ics(i), At: at})
}

// forward delivers ics now, from the organizer.
func (a *aliasRig) forward(ics string) {
	a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: aliasReverse, Sender: aliasOrganizer, ICS: ics})
}

func (a *aliasRig) aliasLog(t *testing.T) store.AliasLog {
	t.Helper()
	log, err := a.aliases().Load()
	if err != nil {
		t.Fatal(err)
	}
	return log
}

func (e *env) aliases() *store.Aliases {
	return store.NewAliases(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
}

// event is pcb's record of uid, which must be there.
func (a *aliasRig) event(t *testing.T, uid string) store.AliasEvent {
	t.Helper()
	for _, ev := range a.aliasLog(t).Events {
		if ev.UID == uid {
			return ev
		}
	}
	t.Fatalf("no record of %s", uid)
	return store.AliasEvent{}
}

// starts are uid's rows at Proton: each one's start, a date's after the start
// it had in its series.
func (a *aliasRig) starts(t *testing.T, uid string) []string {
	t.Helper()
	out := []string{}
	for _, r := range a.proton(t, uid) {
		s := icsTime(time.Unix(r.Start, 0))
		if r.RecurrenceID != nil {
			s = icsTime(time.Unix(*r.RecurrenceID, 0)) + " at " + s
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func (a *aliasRig) wantStarts(t *testing.T, uid string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := a.starts(t, uid); !slices.Equal(got, want) {
		t.Fatalf("rows of %s at Proton: %q, want %q", uid, got, want)
	}
}

// dav is uid's object as CalDAV serves it in calendar cal, "" for a 404.
func (a *aliasRig) dav(t *testing.T, cal, uid string) string {
	t.Helper()
	rec := a.do(t.Context(), http.MethodGet, caldavURL("", answerID, cal, service.ObjectName(uid)), nil)
	switch rec.Code {
	case http.StatusOK:
		return rec.Body.String()
	case http.StatusNotFound:
		return ""
	}
	t.Fatalf("GET %s = %d", uid, rec.Code)
	return ""
}

// wantServed: the event's object over CalDAV holds each of lines.
func (a *aliasRig) wantServed(t *testing.T, lines ...string) {
	t.Helper()
	got := a.dav(t, a.cal, a.uid)
	for _, l := range lines {
		if !strings.Contains(got, l+"\r\n") {
			t.Fatalf("the event as served lacks %q:\n%s", l, got)
		}
	}
}

// wantActivity: the whole activity, as shown, oldest first.
func (a *aliasRig) wantActivity(t *testing.T, want ...string) {
	t.Helper()
	got := []string{}
	for _, e := range a.answerLog(t).Activity {
		got = append(got, service.ActivityText(e))
	}
	if !slices.Equal(got, append([]string{}, want...)) {
		t.Fatalf("activity %q, want %q", got, want)
	}
}

// listings and opened count the calls that list the mailbox, and those that
// read a message.
func (a *aliasRig) listings() int { return a.f.Calls(http.MethodGet, "/mail/v4/messages") }
func (a *aliasRig) opened() int   { return a.f.Calls(http.MethodGet, "/mail/v4/messages/") }

func isRead(id string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Path == "/mail/v4/messages/"+id
	}
}

func TestAliasesOffReadsNoMail(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.setSwitch(t, false)
		a.mail(invite{title: "Kickoff"})
	})
	a.pass(t, 2*time.Minute)
	if n := a.listings() + a.opened(); n != 0 {
		t.Errorf("%d calls to the mailbox with the switch off", n)
	}
	a.wantStarts(t, aliasUID)
	if h := a.health(t); h.AliasesOn {
		t.Error("Health says the aliases are on")
	}
}

// Turning the switch off stops the reading and keeps the events and their
// records; turned on again, what arrived meanwhile is read from where it
// stopped, an update of the event included. The Hub writes the switch to
// state.json as setSwitch does (TestSetAliasesOnAndOff).
func TestSetAliasesOffStopsReading(t *testing.T) {
	t.Parallel()
	const other = "other@x"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.setSwitch(t, false)
	moved := aliasDay.Add(time.Hour)
	a.mail(invite{title: "Kickoff moved", start: moved, seq: 1})
	a.mail(invite{uid: other, title: "Another"})
	a.pass(t, 5*time.Minute)
	if ev := a.event(t, aliasUID); ev.Deleted || ev.Adding() {
		t.Fatalf("record %+v: want it kept", ev)
	}
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, other)
	a.wantActivity(t, "Kickoff: Added from your alias")
	reads := a.listings() + a.opened()
	a.pass(t, 5*time.Minute)
	if n := a.listings() + a.opened(); n != reads {
		t.Errorf("%d calls to the mailbox with the switch off", n-reads)
	}
	a.setSwitch(t, true)
	a.pass(t, 5*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(moved))
	a.wantStarts(t, other, icsTime(aliasDay))
	a.wantActivity(t, "Kickoff: Added from your alias", "Kickoff moved: Updated by the organizer", "Another: Added from your alias")
}

func TestAliasEventAppears(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other := a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.f.SetDefaultCalendar(a.f.Username, other)
		a.cal = other
		a.mail(invite{title: "Kickoff"})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantServed(t, "SUMMARY:Kickoff")
	a.wantActivity(t, "Kickoff: Added from your alias")
	ev := a.event(t, aliasUID)
	if ev.CalendarID != a.cal || ev.Adding() || ev.Alias != aliasAddr || ev.ReverseAlias != aliasReverse {
		t.Errorf("record %+v: want it written, in the default calendar, with the aliases", ev)
	}
	if h := a.health(t); !h.AliasesOn || h.AliasMailFailingSince != nil {
		t.Errorf("Health: on %v, failing since %v", h.AliasesOn, h.AliasMailFailingSince)
	}
	opened, sends := a.opened(), a.sendCalls()
	a.pass(t, 2*time.Minute)
	if a.opened() != opened || a.sendCalls() != sends {
		t.Errorf("the next pass opened %d messages and sent %d writes", a.opened()-opened, a.sendCalls()-sends)
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
}

// Without a default calendar pcb may write to, the first writable one takes
// the event; without any, the email waits.
func TestAliasTargetCalendar(t *testing.T) {
	t.Parallel()
	var def, next string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		def, next = a.cal, a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.f.SetPermissions(def, 96)
		a.cal = next
		a.mail(invite{title: "Kickoff"})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))

	b := newAliasRig(t, protontest.Options{}, func(b *aliasRig) {
		b.f.SetPermissions(b.cal, 96)
		b.mail(invite{title: "Kickoff"})
	})
	b.wantStarts(t, aliasUID)
	if r := b.aliasLog(t).Retries; len(r) != 1 || r[0].Attempts != 1 {
		t.Errorf("without a writable calendar, the emails to try again are %+v; want the one, tried once", r)
	}
}

func TestAliasFirstReadingThirtyDays(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mailAt(invite{uid: "old@example.org", title: "Old email"}, t0.AddDate(0, 0, -31))
		a.mailAt(invite{uid: "over@example.org", title: "Over", start: t0.AddDate(0, 0, -2)}, t0.AddDate(0, 0, -29))
		a.mailAt(invite{title: "Kickoff"}, t0.AddDate(0, 0, -29))
	})
	a.wantStarts(t, "old@example.org")
	a.wantStarts(t, "over@example.org")
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if n := a.opened(); n != 2 {
		t.Errorf("%d messages opened, want the 2 of the last 30 days", n)
	}
}

// The first reading alone takes up an event already in the calendar (a
// logout deleted its record); later, such an email changes nothing.
func TestAliasFirstReadingAdopts(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.stop(t)
	if err := a.aliases().Wipe(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.restart(t)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if ev := a.event(t, aliasUID); ev.Adding() || ev.CalendarID != a.cal {
		t.Fatalf("after the first reading the record is %+v, want the event's", ev)
	}
	a.mail(invite{title: "Kickoff moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))

	if err := a.aliases().Update(t.Context(), func(l *store.AliasLog) error { l.Events = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	a.mail(invite{title: "Kickoff again", start: aliasDay.Add(2 * time.Hour), seq: 2})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	a.wantActivity(t, "Kickoff: Added from your alias", "Kickoff moved: Updated by the organizer", "Kickoff again: Ignored: the event was already in your calendar")
}

// An event the person has in another calendar is there too, be it one pcb
// may not write to.
func TestAliasAlreadyInAnotherCalendar(t *testing.T) {
	t.Parallel()
	for name, perms := range map[string]int{"writable": 127, "read only": 96} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
				other := a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
				a.f.SetPermissions(other, perms)
				a.f.AddEvent(other, protontest.Event{UID: aliasUID, Start: aliasDay.Unix(), End: aliasDay.Unix() + 1800})
			})
			a.mail(invite{title: "Kickoff"})
			a.pass(t, 2*time.Minute)
			a.wantStarts(t, aliasUID)
			a.wantActivity(t, "Kickoff: Ignored: the event was already in your calendar")
		})
	}
}

func TestAliasReadingOncePerMinute(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, nil)
	if n := a.listings(); n != 1 {
		t.Fatalf("%d listings at the first pass, want 1", n)
	}
	pos := a.aliasLog(t).Position
	a.pass(t, time.Minute)
	if p := a.aliasLog(t).Position; pos.IsZero() || !p.Equal(pos) {
		t.Errorf("position %v after an empty listing, want %v", p, pos)
	}
	a.mail(invite{title: "Kickoff"})
	a.pass(t, 59*time.Second)
	if n := a.listings(); n != 2 {
		t.Errorf("%d listings within a minute of the second, want 2", n)
	}
	a.wantStarts(t, aliasUID)
	a.pass(t, time.Second)
	if n := a.listings(); n != 3 {
		t.Errorf("%d listings after a minute, want 3", n)
	}
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if p := a.aliasLog(t).Position; !p.After(pos) {
		t.Errorf("position %v after an email, %v before", p, pos)
	}
}

func TestAliasWriteRetried(t *testing.T) {
	t.Parallel()
	const second = "second@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
		a.mail(invite{title: "Kickoff"})
		a.mail(invite{uid: second, title: "Second"})
	})
	a.wantStarts(t, aliasUID)
	a.wantStarts(t, second, icsTime(aliasDay))
	a.wantActivity(t, "Second: Added from your alias")
	a.pass(t, 29*time.Second)
	a.wantStarts(t, aliasUID)
	if n := a.sendCalls(); n != 2 {
		t.Fatalf("%d writes before the 30 seconds, want 2", n)
	}
	a.pass(t, time.Second)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if n := a.sendCalls(); n != 3 {
		t.Errorf("%d writes in all, want 3", n)
	}
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("emails still to try again: %+v", r)
	}
	a.wantActivity(t, "Second: Added from your alias", "Kickoff: Added from your alias")
}

// The delays are the answers': 30 s, 2 min, 10 min, then hourly; after 7
// days the change is given up, with one line of activity.
func TestAliasWriteGivenUp(t *testing.T) {
	t.Parallel()
	later := aliasDay.AddDate(0, 1, 0)
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.hook(nil, failing(http.StatusInternalServerError, a.isSync))
		a.mail(invite{title: "Kickoff", start: later})
	})
	next := func() time.Duration {
		r := a.aliasLog(t).Retries
		if len(r) != 1 {
			t.Fatalf("emails to try again: %+v, want one", r)
		}
		return r[0].NextTry.Sub(a.clk.Now())
	}
	for i, want := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour} {
		if got := next(); got != want {
			t.Errorf("after %d failures the next try is in %v, want %v", i+1, got, want)
		}
		a.pass(t, want)
	}
	a.mail(invite{title: "Kickoff later", start: later.Add(time.Hour), seq: 1})
	a.pass(t, 6*24*time.Hour)
	a.wantActivity(t)
	a.hook(nil, nil)
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.pass(t, 24*time.Hour)
	// Its event's later email is free at once.
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change", "Kickoff later: Added from your alias")
	a.wantStarts(t, aliasUID, icsTime(later.Add(time.Hour)))
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("emails still to try again: %+v", r)
	}
}

// A change Proton refuses ends at once, and the event's later emails go on.
func TestAliasWriteRefused(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	refuse.Store(true)
	a := newAliasRig(t, protontest.Options{Write: protontest.WriteOptions{Lab: func(string, bool) protontest.LabAnswer {
		if refuse.Swap(false) {
			return protontest.LabAnswer{Code: 2001}
		}
		return protontest.LabAnswer{}
	}}}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		a.mail(invite{title: "Kickoff later", start: aliasDay.Add(time.Hour), seq: 1})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change", "Kickoff later: Added from your alias")
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("emails still to try again: %+v", r)
	}
}

// Nothing is kept of an event that never reached the calendar.
func TestAliasRefusedEventLeavesNoRecord(t *testing.T) {
	t.Parallel()
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		a := newAliasRig(t, protontest.Options{Write: protontest.WriteOptions{Lab: func(string, bool) protontest.LabAnswer {
			return protontest.LabAnswer{Code: 2001}
		}}}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
		a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change")
		if ev := a.aliasLog(t).Events; len(ev) != 0 {
			t.Errorf("records %+v", ev)
		}
	})
	t.Run("over before its retry", func(t *testing.T) {
		t.Parallel()
		a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
			a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
			a.mail(invite{title: "Kickoff", start: t0})
		})
		if ev := a.aliasLog(t).Events; len(ev) != 1 {
			t.Fatalf("records %+v while the email waits, want one", ev)
		}
		a.pass(t, time.Hour)
		a.wantActivity(t, "Kickoff: Ignored: the event is over")
		if ev := a.aliasLog(t).Events; len(ev) != 0 {
			t.Errorf("records %+v", ev)
		}
	})
}

// A write that waits holds back its event's later emails, and no other's.
func TestAliasLaterEmailsOfTheEventWait(t *testing.T) {
	t.Parallel()
	const other = "other@example.org"
	moved, again := aliasDay.Add(time.Hour), aliasDay.Add(2*time.Hour)
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.mail(invite{title: "Kickoff 2", start: moved, seq: 1})
	a.mail(invite{title: "Kickoff 3", start: again, seq: 2})
	a.mail(invite{uid: other, title: "Other"})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, other, icsTime(aliasDay))
	if r := a.aliasLog(t).Retries; len(r) != 2 || r[0].Attempts != 1 || r[1].Attempts != 0 {
		t.Fatalf("to try again %+v; want the failed one, then the waiting one, which did not fail", r)
	}
	opened := a.opened()
	a.pass(t, 10*time.Second)
	if n := a.opened() - opened; n != 0 {
		t.Errorf("%d messages opened while both wait", n)
	}
	a.pass(t, 20*time.Second)
	a.wantStarts(t, aliasUID, icsTime(again))
	a.wantActivity(t, "Kickoff: Added from your alias", "Other: Added from your alias", "Kickoff 2: Updated by the organizer", "Kickoff 3: Updated by the organizer")
}

// An email that cannot be read stops the reading there, as its event is not
// known, until its fourth failure.
func TestAliasUnreadEmailHoldsTheOthers(t *testing.T) {
	t.Parallel()
	const second = "second@example.org"
	var first string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{uid: "zero@example.org", title: "Zero"})
		first = a.mail(invite{title: "Kickoff"})
		a.mail(invite{uid: second, title: "Second"})
		a.hook(nil, failing(http.StatusServiceUnavailable, isRead(first)))
	})
	a.wantStarts(t, "zero@example.org", icsTime(aliasDay))
	failed := a.clk.Now()
	listings := a.listings()
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 10 * time.Minute} {
		a.wantStarts(t, second)
		if log := a.aliasLog(t); !log.Position.IsZero() || log.Stopped.MessageID != first || log.Stopped.Attempts != i+1 || len(log.Retries) != 0 {
			t.Fatalf("after %d failures: position %v, stopped at %+v, to try again %+v", i+1, log.Position, log.Stopped, log.Retries)
		}
		if since := a.health(t).AliasMailFailingSince; since == nil || !since.Equal(failed) {
			t.Errorf("failing since %v, want %v", since, failed)
		}
		a.pass(t, wait)
	}
	if n := a.listings() - listings; n != 3 {
		t.Errorf("%d listings for the 3 retries", n)
	}
	a.wantStarts(t, second, icsTime(aliasDay))
	a.wantStarts(t, aliasUID)
	log := a.aliasLog(t)
	if log.Position.IsZero() || log.Stopped.MessageID != "" || len(log.Retries) != 1 || log.Retries[0].MessageID != first ||
		!log.Retries[0].NextTry.Equal(a.clk.Now().Add(time.Hour)) {
		t.Fatalf("after the fourth failure: position %v, stopped at %+v, to try again %+v", log.Position, log.Stopped, log.Retries)
	}
	a.hook(nil, nil)
	// Read at last, its write starts its own delays.
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.pass(t, time.Hour)
	a.pass(t, 30*time.Second)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantActivity(t, "Zero: Added from your alias", "Second: Added from your alias", "Kickoff: Added from your alias")
}

// The stopped email is not tried before its delay.
func TestAliasUnreadEmailWaitsItsDelay(t *testing.T) {
	t.Parallel()
	var id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		id = a.mail(invite{title: "Kickoff"})
		a.hook(nil, failing(http.StatusServiceUnavailable, isRead(id)))
	})
	a.pass(t, time.Minute) // the second failure: 2 minutes
	a.hook(nil, nil)
	opened := a.opened()
	a.pass(t, time.Minute)
	if a.opened() != opened {
		t.Error("the email was read again a minute after its second failure")
	}
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
}

// An email deleted before it is read, or that holds no invitation, stops
// nothing.
func TestAliasGoneAndUnusableEmails(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		gone := a.mail(invite{uid: "gone@example.org", title: "Gone"})
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			if isRead(gone)(r) {
				return protonSays(r, http.StatusUnprocessableEntity, 2501), nil
			}
			return nil, nil
		})
		a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Subject: "no alias", ICS: "x"})
		a.mail(invite{title: "Kickoff"})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantActivity(t, "(no title): Ignored: the email holds no invitation pcb can read", "Kickoff: Added from your alias")
	opened := a.opened()
	a.pass(t, time.Minute)
	if a.opened() != opened {
		t.Error("an email dealt with was opened again")
	}
}

// Anybody who knows an alias can send a title as long as a calendar file may
// be. The activity, which is served whole, keeps the start of it, and of the
// organizer's address; a title of 300 characters is whole.
func TestAliasActivityKeepsTheStartOfATitle(t *testing.T) {
	t.Parallel()
	const reason = "the alias is not among the guests"
	whole, name := strings.Repeat("é", 300), strings.Repeat("o", 400)+"@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		for _, title := range []string{strings.Repeat("é", 400_000), whole} {
			ics := strings.ReplaceAll(a.ics(invite{title: title}), aliasAddr, "someone@example.org")
			a.forward(strings.ReplaceAll(ics, aliasOrganizer, name))
		}
	})
	got := a.answerLog(t).Activity
	if len(got) != 2 {
		t.Fatalf("%d lines of activity, want 2", len(got))
	}
	for i, title := range []string{whole + "…", whole} {
		if e := got[i]; e.Title != title || e.Counterparty != name[:300]+"…" || e.Detail != reason {
			t.Errorf("line %d: a title of %d bytes, from %q, %q; want %d bytes, the address cut, %q", i, len(e.Title), e.Counterparty, e.Detail, len(title), reason)
		}
	}
}

// The rate limit's wait is kept: nothing is asked of Proton for the aliases
// before its end, and nothing is lost.
func TestAliasRetryAfterHonoured(t *testing.T) {
	t.Parallel()
	const second = "second@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusTooManyRequests, 0, 300)
		a.mail(invite{title: "Kickoff"})
		a.mail(invite{uid: second, title: "Second"})
	})
	a.wantStarts(t, second) // not asked of Proton in that reading either
	// Kept in the file too, for a restart meanwhile.
	if r := a.aliasLog(t).Retries; len(r) != 1 || !r[0].NextTry.Equal(a.clk.Now().Add(300*time.Second)) {
		t.Errorf("to try again %+v, want the first email in 300 seconds", r)
	}
	mail, sends := a.listings()+a.opened(), a.sendCalls()
	a.pass(t, 299*time.Second)
	if n, m := a.listings()+a.opened(), a.sendCalls(); n != mail || m != sends {
		t.Errorf("%d mail calls and %d writes before the Retry-After's end", n-mail, m-sends)
	}
	a.pass(t, time.Second)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, second, icsTime(aliasDay))
}

// A cancellation that landed while its confirmation was lost shows once.
func TestAliasCancelUnconfirmedShownOnce(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	var lost atomic.Bool
	a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		switch {
		case a.isSync(r):
			res, err := send()
			if err == nil {
				_ = res.Body.Close()
			}
			lost.Store(true)
			return nil, errReset
		case lost.Load() && a.isReadBack(r):
			return nil, errReset
		}
		return send()
	})
	a.mail(invite{title: "Kickoff", method: "CANCEL", seq: 1})
	a.pass(t, time.Minute)
	if !lost.Load() {
		t.Fatal("no cancellation was sent")
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
	a.tr.set(nil)
	sends := a.sendCalls()
	a.pass(t, 30*time.Second)
	a.pass(t, time.Minute)
	a.wantServed(t, "STATUS:CANCELLED")
	a.wantActivity(t, "Kickoff: Added from your alias", "Kickoff: Cancelled by the organizer")
	if a.sendCalls() != sends {
		t.Error("the cancellation was sent again")
	}
	if ev := a.event(t, aliasUID); ev.Series == nil || !ev.Series.Cancelled {
		t.Errorf("record %+v, want the event cancelled", ev)
	}
}

func TestAliasCrashAfterSyncIsAdopted(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.svc.SetWriteFault(func(stage string) error {
			if stage == "aliases" && a.sendCalls() > 0 {
				return errors.New("pcb is gone")
			}
			return nil
		})
		a.mail(invite{title: "Kickoff"})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if ev := a.event(t, aliasUID); !ev.Adding() {
		t.Fatalf("record %+v: the scenario needs the one saved before the write", ev)
	}
	a.wantActivity(t)
	a.stop(t)
	a.restart(t)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if ev := a.event(t, aliasUID); ev.Adding() {
		t.Error("the record still waits for the event after the restart")
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
	a.mail(invite{title: "Kickoff moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
}

// movedDate sends a series, then its second date moved by 5 hours, and
// returns both rows' starts.
func (a *aliasRig) movedDate(t *testing.T) (series, date string) {
	t.Helper()
	day2 := aliasDay.AddDate(0, 0, 1)
	a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4"})
	a.mail(invite{title: "Daily", rid: day2, start: day2.Add(5 * time.Hour), seq: 1})
	return icsTime(aliasDay), icsTime(day2) + " at " + icsTime(day2.Add(5*time.Hour))
}

// dropDate deletes the row of a single date, as Proton does by itself.
func (a *aliasRig) dropDate(t *testing.T) {
	t.Helper()
	for _, r := range a.proton(t, aliasUID) {
		if r.RecurrenceID != nil {
			a.f.DeleteEvent(a.cal, r.ID)
			return
		}
	}
	t.Fatal("no row of a single date")
}

// dropEvent deletes the event's one row, as the person does.
func (a *aliasRig) dropEvent(t *testing.T) {
	t.Helper()
	rows := a.proton(t, aliasUID)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	a.f.DeleteEvent(a.cal, rows[0].ID)
}

func TestAliasDatesDeletedByProtonComeBack(t *testing.T) {
	t.Parallel()
	var series, date string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, date = a.movedDate(t) })
	a.wantStarts(t, aliasUID, series, date)
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, series, date)
	a.dropDate(t)
	a.wantStarts(t, aliasUID, series)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, series, date)
	a.wantServed(t, "SUMMARY:Daily renamed")
	// The organizer changed nothing: no activity.
	a.wantActivity(t, "Daily: Added from your alias", "Daily: Updated by the organizer", "Daily renamed: Updated by the organizer")

	// Past the 10 minutes, a date that goes was deleted by the person.
	a.pass(t, 11*time.Minute)
	a.dropDate(t)
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, series)
}

// A date whose write fails comes back at a later pass; one Proton refuses
// is not sent for ever.
func TestAliasDatesRestoreFails(t *testing.T) {
	t.Parallel()
	var code atomic.Int32
	var series, date string
	a := newAliasRig(t, protontest.Options{Write: protontest.WriteOptions{Lab: func(string, bool) protontest.LabAnswer {
		return protontest.LabAnswer{Code: int(code.Load())}
	}}}, func(a *aliasRig) { series, date = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.dropDate(t)
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, series)
	a.pass(t, 30*time.Second)
	a.wantStarts(t, aliasUID, series, date)

	a.dropDate(t)
	code.Store(2001)
	sends := a.sendCalls()
	a.pass(t, 10*time.Second)
	a.pass(t, time.Hour)
	if n := a.sendCalls() - sends; n != 1 {
		t.Errorf("a refused date was sent %d times, want once", n)
	}
}

// While a change of the series waits for its next try, the record is the one
// of before it: it puts back no date.
func TestAliasDatesWaitForTheSeries(t *testing.T) {
	t.Parallel()
	var series string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, _ = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.mail(invite{title: "Daily moved", start: aliasDay.Add(time.Hour), rule: "FREQ=DAILY;COUNT=4", seq: 3})
	a.dropDate(t)
	a.pass(t, time.Minute)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, series)
	a.pass(t, 20*time.Second)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
}

// The dates come back too when pcb was away for the whole 10 minutes.
func TestAliasDatesComeBackAfterAnAbsence(t *testing.T) {
	t.Parallel()
	var series, date string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, date = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.stop(t)
	a.dropDate(t)
	a.clk.advance(time.Hour)
	a.restart(t)
	a.wantStarts(t, aliasUID, series, date)
}

func TestAliasDeletedStaysDeleted(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.dropEvent(t)
	for seq := 1; seq <= 2; seq++ {
		a.mail(invite{title: "Kickoff again", start: aliasDay.Add(time.Hour), seq: seq})
		a.pass(t, 2*time.Minute)
		a.wantStarts(t, aliasUID)
		if !a.event(t, aliasUID).Deleted {
			t.Fatal("the record does not say that the person deleted the event")
		}
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
}

// asStored is the event as the fake takes it, to put it elsewhere.
func (a *aliasRig) asStored(t *testing.T) protontest.Event {
	t.Helper()
	_, card, _ := strings.Cut(a.dav(t, a.cal, aliasUID), "BEGIN:VEVENT\r\n")
	card, _, _ = strings.Cut(card, "END:VEVENT\r\n")
	return protontest.Event{UID: aliasUID, Start: aliasDay.Unix(), End: aliasDay.Unix() + 1800, Card: card}
}

func TestAliasMovedToOtherCalendarFollowed(t *testing.T) {
	t.Parallel()
	var other string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.mail(invite{title: "Kickoff"})
	})
	same := a.asStored(t)
	a.dropEvent(t)
	a.f.AddEvent(other, same)
	moved := aliasDay.Add(time.Hour)
	a.mail(invite{title: "Kickoff moved", start: moved, seq: 1})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID)
	a.cal = other
	a.wantStarts(t, aliasUID, icsTime(moved))
	if ev := a.event(t, aliasUID); ev.CalendarID != other || ev.Deleted {
		t.Errorf("record %+v, want it in the other calendar", ev)
	}
}

// The calendar that held the event is gone: so is the event.
func TestAliasCalendarDeleted(t *testing.T) {
	t.Parallel()
	var work string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		work = a.cal
		a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.mail(invite{title: "Kickoff"})
	})
	a.f.RemoveCalendar(a.f.Username, work)
	a.mail(invite{title: "Kickoff moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.pass(t, 2*time.Minute)
	if !a.event(t, aliasUID).Deleted {
		t.Error("the record does not say that the event is gone")
	}
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("emails to try again: %+v", r)
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
}

func TestAliasDeletedDateThenSeriesInvited(t *testing.T) {
	t.Parallel()
	day2 := aliasDay.AddDate(0, 0, 1)
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "One date", rid: day2, start: day2.Add(5 * time.Hour)})
	})
	a.wantStarts(t, aliasUID, icsTime(day2)+" at "+icsTime(day2.Add(5*time.Hour)))
	a.dropDate(t)
	a.mail(invite{title: "One date", rid: day2, start: day2.Add(6 * time.Hour), seq: 1})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID)
	if ev := a.event(t, aliasUID); ev.Deleted || !slices.Equal(ev.DeletedDates, []int64{day2.Unix()}) {
		t.Fatalf("deleted %v, dates %v; want the date alone", ev.Deleted, ev.DeletedDates)
	}
	a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4", seq: 1})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
}

func TestAliasTwentyAnHour(t *testing.T) {
	t.Parallel()
	uid := func(i int) string { return fmt.Sprintf("many-%02d@example.org", i) }
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		for i := range 25 {
			a.mail(invite{uid: uid(i), title: fmt.Sprintf("Event %d", i)})
		}
	})
	count := func() (n int) {
		for i := range 25 {
			n += len(a.proton(t, uid(i)))
		}
		return n
	}
	if n := count(); n != 20 {
		t.Fatalf("%d events at once, want 20", n)
	}
	log := a.aliasLog(t)
	if len(log.Retries) != 5 || slices.ContainsFunc(log.Retries, func(r store.AliasRetry) bool { return r.Attempts != 0 || !r.Since.IsZero() }) {
		t.Fatalf("to try again: %+v; want 5 that wait without a failure", log.Retries)
	}
	// An update of an event that waits waits behind it.
	a.mail(invite{uid: uid(24), title: "Event 24 moved", start: aliasDay.Add(time.Hour), seq: 1})
	opened := a.opened()
	a.pass(t, 59*time.Minute)
	if n := count(); n != 20 {
		t.Fatalf("%d events within the hour, want 20", n)
	}
	if n := a.opened() - opened; n != 1 {
		t.Errorf("%d messages opened within the hour, want the new one alone", n)
	}
	a.pass(t, time.Minute)
	if n := count(); n != 25 {
		t.Fatalf("%d events an hour later, want 25", n)
	}
	a.wantStarts(t, uid(24), icsTime(aliasDay.Add(time.Hour)))
}

// A pass reads the log as often whatever waits in it: an email that is not due
// yet, over the hourly limit or behind another of its event costs no reading.
func TestAliasWaitingEmailsCostNoReading(t *testing.T) {
	t.Parallel()
	var loads atomic.Int32
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.svc.SetWriteFault(func(stage string) error {
			if stage == "aliases-load" {
				loads.Add(1)
			}
			return nil
		})
	})
	count := func() int32 {
		loads.Store(0)
		a.pass(t, 10*time.Second)
		return loads.Load()
	}
	none := count()
	if none == 0 {
		t.Fatal("no reading of the log was counted")
	}
	now := a.clk.Now()
	if err := a.aliases().Update(t.Context(), func(l *store.AliasLog) error {
		l.Added = slices.Repeat([]time.Time{now}, 20)
		for i := range 50 {
			later := store.AliasRetry{MessageID: fmt.Sprintf("later-%d", i), UID: fmt.Sprintf("later-%d", i), Time: now, NextTry: now.Add(time.Hour)}
			over := store.AliasRetry{MessageID: fmt.Sprintf("over-%d", i), UID: fmt.Sprintf("over-%d", i), Time: now, NextTry: now, OverLimit: true}
			behind := store.AliasRetry{MessageID: fmt.Sprintf("behind-%d", i), UID: "later-0", Time: now}
			l.Retries = append(l.Retries, later, over, behind)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	opened := a.opened()
	if n := count(); n != none {
		t.Errorf("the log is read %d times with 150 emails waiting, want %d as with none", n, none)
	}
	if n := a.opened() - opened; n != 0 || len(a.aliasLog(t).Retries) != 150 {
		t.Errorf("%d messages opened, %d emails waiting; want none and 150", n, len(a.aliasLog(t).Retries))
	}
}

// The emails over the limit are opened again only for a free place.
func TestAliasLimitFreedOneByOne(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		added := append([]time.Time{t0.Add(-30 * time.Minute)}, slices.Repeat([]time.Time{t0}, 19)...)
		if err := a.aliases().Update(t.Context(), func(l *store.AliasLog) error { l.Added = added; return nil }); err != nil {
			t.Fatal(err)
		}
		for _, uid := range []string{"one@example.org", "two@example.org", "three@example.org"} {
			a.mail(invite{uid: uid, title: uid})
		}
	})
	opened := a.opened()
	a.pass(t, 30*time.Minute)
	a.wantStarts(t, "one@example.org", icsTime(aliasDay))
	a.wantStarts(t, "two@example.org")
	if n := a.opened() - opened; n != 1 {
		t.Errorf("%d messages opened for one free place", n)
	}
}

func TestAliasRecordsPurged(t *testing.T) {
	t.Parallel()
	const endless = "endless@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		a.mail(invite{uid: endless, title: "Endless", rule: "FREQ=WEEKLY"})
	})
	ends := aliasDay.Add(30 * time.Minute)
	if got := a.event(t, aliasUID).Ends; !got.Equal(ends) {
		t.Fatalf("the record ends %v, want %v", got, ends)
	}
	a.pass(t, ends.AddDate(0, 0, 30).Add(-time.Second).Sub(a.clk.Now()))
	a.event(t, aliasUID)
	a.pass(t, time.Minute)
	log := a.aliasLog(t)
	if len(log.Events) != 1 || log.Events[0].UID != endless {
		t.Errorf("records left %+v, want the endless series alone", log.Events)
	}
	if len(log.Added) != 0 || len(log.Handled) != 2 {
		// The handled ones stay beside the position, which no new mail moved.
		t.Errorf("left: added %v, handled %v", log.Added, log.Handled)
	}
}

func TestAliasMailFailureKeepsPass(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.f.DenyMail(true)
		a.mail(invite{title: "Kickoff"})
	})
	since := a.clk.Now()
	for range 2 { // the later failure keeps the first one's time
		h := a.health(t)
		if h.LastPass == nil || !h.LastPass.OK {
			t.Fatalf("last pass %+v, want it through", h.LastPass)
		}
		if h.AliasMailFailingSince == nil || !h.AliasMailFailingSince.Equal(since) {
			t.Fatalf("failing since %v, want %v", h.AliasMailFailingSince, since)
		}
		a.pass(t, time.Minute)
	}
	a.f.DenyMail(false)
	a.pass(t, time.Minute)
	if s := a.health(t).AliasMailFailingSince; s != nil {
		t.Errorf("still failing since %v after a reading", s)
	}
	a.wantStarts(t, aliasUID, icsTime(aliasDay))

	a.f.DenyMail(true)
	a.pass(t, time.Minute)
	a.setSwitch(t, false)
	if s := a.health(t).AliasMailFailingSince; s != nil {
		t.Errorf("failing since %v with the switch off", s)
	}
}

// aliasAlerts are the alerts of the aliases' mail, as the account shows them.
func (a *aliasRig) aliasAlerts(t *testing.T) []ctl.Alert {
	t.Helper()
	h := a.health(t)
	return slices.DeleteFunc(ctl.Alerts(ctl.AlertInput{Account: "acc", Login: service.Status{Phase: "ready"}, Health: &h, Now: a.clk.Now()}),
		func(al ctl.Alert) bool { return al.Code != ctl.CodeAliasMailUnread })
}

// aliasFix is the way out the alert names, "" without an alert.
func (a *aliasRig) aliasFix(t *testing.T) string {
	t.Helper()
	switch got := a.aliasAlerts(t); len(got) {
	case 0:
		return ""
	case 1:
		return got[0].Fix
	default:
		t.Fatalf("alerts %+v, want one", got)
		return ""
	}
}

// What the alert says to do, by cause.
const (
	aliasMailFix   = "run pcb login; if it stays, wait, as pcb tries again by itself, or run pcb account aliases off"
	aliasDamageFix = "the file aliases.sealed is damaged: restore it from a backup, or run pcb logout, pcb login, then pcb account aliases on (the logout also turns the answers switch off and deletes the unfinished answers, the activity and what pcb kept of these events)"
)

// The alert names the way out of its cause. A logout, which deletes the
// unfinished answers, the activity and the records, cures a damaged
// aliases.sealed alone.
func TestAliasAlertNamesTheWayOut(t *testing.T) {
	t.Parallel()
	inFile := func(content string) func(*testing.T, *aliasRig) {
		return func(t *testing.T, a *aliasRig) {
			if err := os.WriteFile(a.aliases().Path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		fail func(t *testing.T, a *aliasRig)
		want func(fix string) bool
	}{
		"mail refused": {func(_ *testing.T, a *aliasRig) { a.f.DenyMail(true) }, func(fix string) bool { return fix == aliasMailFix }},
		"mail limited": {func(_ *testing.T, a *aliasRig) {
			a.hook(nil, failing(http.StatusTooManyRequests, func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/mail/") }))
		}, func(fix string) bool { return fix == aliasMailFix }},
		"damaged": {inFile("garbage"), func(fix string) bool { return fix == aliasDamageFix }},
		"newer":   {inFile(`{"version":99}`), func(fix string) bool { return fix == "upgrade pcb" }},
		"not readable": {func(t *testing.T, a *aliasRig) { // a directory: root reads any file
			if err := errors.Join(os.Remove(a.aliases().Path), os.Mkdir(a.aliases().Path, 0o700)); err != nil {
				t.Fatal(err)
			}
		}, func(fix string) bool { return strings.Contains(fix, "check the permissions of the state directory") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
			tc.fail(t, a)
			a.pass(t, time.Minute)
			a.pass(t, time.Hour)
			fix := a.aliasFix(t)
			if !tc.want(fix) {
				t.Errorf("fix = %q", fix)
			}
			if strings.Contains(fix, "logout") != (name == "damaged") {
				t.Errorf("fix = %q: a logout is the way out of a damaged file alone", fix)
			}
		})
	}
}

// The way out follows the last reading, the failing time stays the first
// one's: also when the file opens again but an email that could not be read
// is not due.
func TestAliasAlertFollowsTheLastReading(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		id := a.mail(invite{title: "Kickoff"})
		a.hook(nil, failing(http.StatusServiceUnavailable, isRead(id)))
	})
	since := a.clk.Now()
	want := func(when, fix string) {
		t.Helper()
		if got := a.aliasFix(t); got != fix {
			t.Errorf("%s: fix = %q, want %q", when, got, fix)
		}
		if s := a.health(t).AliasMailFailingSince; s == nil || !s.Equal(since) {
			t.Errorf("%s: failing since %v, want %v", when, s, since)
		}
	}
	a.pass(t, time.Hour)
	want("an email that cannot be read", aliasMailFix)
	path := a.aliases().Path
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.pass(t, 30*time.Second)
	want("then the file damaged", aliasDamageFix)
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	opened := a.opened()
	a.pass(t, 30*time.Second)
	if a.opened() != opened {
		t.Fatal("the email was tried: this is not the case to check")
	}
	want("then the file back", aliasMailFix)
}

// A file that reads but cannot be written fails when there is something to
// write alone: the passes in between, which list nothing, do not change what
// the alert says.
func TestAliasAlertStaysBetweenTwoListings(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, nil)
	a.svc.SetWriteFault(func(stage string) error {
		if stage == "aliases" {
			return &fs.PathError{Op: "open", Path: "aliases.sealed", Err: fs.ErrPermission}
		}
		return nil
	})
	a.mail(invite{title: "Kickoff"})
	a.pass(t, time.Minute)
	a.pass(t, time.Hour)
	for _, d := range []time.Duration{0, 30 * time.Second, 30 * time.Second} {
		if d > 0 {
			a.pass(t, d)
		}
		if fix := a.aliasFix(t); !strings.Contains(fix, "check the permissions of the state directory") {
			t.Errorf("fix = %q, want the permissions named", fix)
		}
	}
}

// aliases.sealed that cannot be opened stops the reading: after an hour the
// alert says so. It clears once the file reads again, or by the way out it
// names: a logout, a login and the switch turned on.
func TestAliasLogUnreadableRaisesTheAlert(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	path := a.aliases().Path
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	damage := func() {
		t.Helper()
		if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	damage()
	a.pass(t, time.Minute)
	a.pass(t, 59*time.Minute)
	if got := a.aliasAlerts(t); len(got) != 0 {
		t.Errorf("59 minutes after the first failure: %+v, want no alert", got)
	}
	a.pass(t, time.Minute)
	if got := a.aliasAlerts(t); len(got) != 1 {
		t.Fatalf("an hour after the first failure: %+v, want one alert", got)
	}

	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	a.pass(t, time.Minute)
	if s := a.health(t).AliasMailFailingSince; s != nil {
		t.Errorf("failing since %v though the file reads again", s)
	}

	damage()
	a.pass(t, time.Minute)
	a.pass(t, time.Hour)
	if got := a.aliasAlerts(t); len(got) != 1 {
		t.Fatalf("damaged again for an hour: %+v, want one alert", got)
	}
	a.stop(t)
	a.reopen(t)
	if _, err := a.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	a.clk.advance(2 * time.Minute) // the login guard
	a.signIn(t)
	a.setSwitch(t, true)
	a.mail(invite{uid: "second@example.org", title: "Second"})
	a.restart(t)
	a.pass(t, 2*time.Hour)
	if s := a.health(t).AliasMailFailingSince; s != nil {
		t.Errorf("failing since %v after a logout and a login", s)
	}
	a.wantStarts(t, "second@example.org", icsTime(aliasDay))
}

// A reading is cut at its time limit, which leaves room in a minute for the
// read back of a write (30 s); what is left goes on at the next one.
func TestAliasReadingCutGoesOn(t *testing.T) {
	t.Parallel()
	const second = "second@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		id := a.mail(invite{uid: second, title: "Second"})
		hold := a.f.HoldNext(http.MethodGet, "/mail/v4/messages/"+id)
		t.Cleanup(hold.Release)
		a.svc.SetAliasTimer(func(budget time.Duration, cut func()) {
			if budget > 30*time.Second {
				t.Errorf("a reading may take %v", budget)
			}
			go func() {
				select {
				case <-hold.Reached(): // in the first reading alone
					cut()
				case <-t.Context().Done():
				}
			}()
		})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, second)
	a.svc.SetAliasTimer(func(time.Duration, func()) {})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, second, icsTime(aliasDay))
	a.wantActivity(t, "Kickoff: Added from your alias", "Second: Added from your alias")
}

// An address added since the keys were unlocked receives an invitation too.
func TestAliasEmailAtANewAddress(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	id := a.f.AddAddress(a.f.Username, "new@proton.local")
	a.f.SetAddressOrder(a.f.Username, "new@proton.local")
	a.mail(invite{uid: "second@example.org", title: "Second"})
	a.pass(t, time.Minute)
	a.wantStarts(t, "second@example.org", icsTime(aliasDay))
	if ev := a.event(t, "second@example.org"); ev.MailboxID != id {
		t.Errorf("mailbox %q, want the new address", ev.MailboxID)
	}
}

func TestAliasLogsNoPersonalData(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			if a.isSync(r) && a.sendCalls() > 0 {
				return protonSays(r, http.StatusInternalServerError, 0), nil
			}
			return nil, nil
		})
		a.mail(invite{uid: "uid-added", title: "Title added"})
		a.mail(invite{uid: "uid-ignored", title: "Title ignored", start: t0.AddDate(0, 0, -2)})
		a.mail(invite{uid: "uid-failed", title: "Title failed"})
	})
	a.wantStarts(t, "uid-added", icsTime(aliasDay))
	if r := a.aliasLog(t).Retries; len(r) != 1 || r[0].UID != "uid-failed" {
		t.Fatalf("to try again %+v; the scenario needs the failed one", r)
	}
	got := a.logs.String()
	if !strings.Contains(got, "alias invitation") {
		t.Fatalf("the failure is not logged:\n%s", got)
	}
	for _, s := range []string{"uid-", "Title", "example.org"} {
		if strings.Contains(got, s) {
			t.Errorf("the log holds %q:\n%s", s, got)
		}
	}
}

// The emails Google, Outlook and Proton really sent, or as they write them,
// in the order they came: received together, or one a minute, they leave
// the same rows.
func TestAliasRealEmails(t *testing.T) {
	t.Parallel()
	files := []string{
		"series-renamed", "series-renamed-moved-date", "series-renamed-cancelled-date-no-alias",
		"series-moved-1-cancel-date-seq2", "series-moved-2-cancel-date", "series-moved-3-series-seq1",
		"event-renamed", "event-moved", "event-cancelled",
		"series2-request", "series2-date-moved", "series2-date-cancelled", "series2-moved-1-cancel-date", "series2-moved-2-series",
		"series2-date-moved-again", "series2-cancelled",
		"outlook-request", "proton-request",
	}
	for name, together := range map[string]bool{"together": true, "one a minute": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
				a.clk.advance(time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC).Sub(t0))
			})
			for _, f := range files {
				ics, err := os.ReadFile("testdata/alias/" + f + ".ics")
				if err != nil {
					t.Fatal(err)
				}
				a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: aliasReverse, Sender: aliasOrganizer, ICS: string(ics)})
				if !together {
					a.pass(t, time.Minute)
				}
			}
			a.pass(t, time.Minute)
			const series2 = "0f8347e4a8dbfa79be00@example.org"
			a.wantStarts(t, "e926d144fbb442937e87@example.org", "20261221T090000Z")
			a.wantStarts(t, "e20d5884aa865995ca5f@example.org", "20261221T160000Z")
			a.wantStarts(t, series2, "20261221T110000Z", "20261223T110000Z at 20261223T140000Z")
			a.wantStarts(t, "040000008200E00074C5B7101A82E00800000000A0B1C2D3E4F5DC01000000000000000010000000AABBCCDDEEFF00112233445566778899", "20270705T080000Z")
			a.wantStarts(t, "a18d1e2ad507e98abe22@example.org", "20261221T090000Z")
			if n := strings.Count(a.dav(t, a.cal, series2), "STATUS:CANCELLED"); n != 2 {
				t.Errorf("%d cancelled events in the cancelled series, want its 2 rows", n)
			}
			log := a.aliasLog(t)
			if len(log.Retries) != 0 || len(log.Events) != 5 {
				t.Errorf("to try again %+v, %d records; want none and 5", log.Retries, len(log.Events))
			}
			for _, e := range a.answerLog(t).Activity {
				if e.Kind == store.ActivityAliasIgnored {
					t.Errorf("activity %q", service.ActivityText(e))
				}
			}
		})
	}
}

// An email that can never be read ends too.
func TestAliasUnreadEmailGivenUp(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.hook(nil, failing(http.StatusServiceUnavailable, isRead(a.mail(invite{title: "Kickoff"}))))
	})
	for _, wait := range []time.Duration{time.Minute, 2 * time.Minute, 10 * time.Minute, 6 * 24 * time.Hour} {
		a.pass(t, wait)
	}
	if r := a.aliasLog(t).Retries; len(r) != 1 || r[0].Attempts != 5 {
		t.Fatalf("to try again after 6 days: %+v", r)
	}
	a.wantActivity(t)
	a.pass(t, 24*time.Hour)
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("still to try again: %+v", r)
	}
	a.wantActivity(t, "(no title): Ignored: the email holds no invitation pcb can read")
}

// What Serve's end cuts did not fail: the next start goes on at once.
func TestAliasServeStopIsNoFailure(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(a *aliasRig, id string) *protontest.Hold{
		"while reading": func(a *aliasRig, id string) *protontest.Hold {
			return a.f.HoldNext(http.MethodGet, "/mail/v4/messages/"+id)
		},
		"while writing": func(a *aliasRig, _ string) *protontest.Hold { return a.f.HoldNext(http.MethodPut, a.syncPath()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAliasRig(t, protontest.Options{}, nil)
			h := hold(a, a.mail(invite{title: "Kickoff"}))
			defer h.Release()
			a.clk.advance(time.Minute)
			a.s.resume <- struct{}{}
			<-h.Reached()
			a.stop(t)
			log := a.aliasLog(t)
			for _, r := range append(log.Retries, log.Stopped) {
				if r.Attempts != 0 || !r.Since.IsZero() {
					t.Errorf("a failure is counted: %+v", r)
				}
			}
			a.restart(t)
			a.wantStarts(t, aliasUID, icsTime(aliasDay))
			a.wantActivity(t, "Kickoff: Added from your alias")
		})
	}
}

// A row whose key packet changed is not written to, as by any other write.
func TestAliasChangedKeyPacketRefused(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.f.UpdateEvent(a.cal, a.proton(t, aliasUID)[0].ID, a.asStored(t))
	sends := a.sendCalls()
	a.mail(invite{title: "Kickoff moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.pass(t, time.Minute)
	if a.sendCalls() != sends {
		t.Error("the row was written to")
	}
	a.wantActivity(t, "Kickoff: Added from your alias", "Kickoff moved: Ignored: Proton Calendar refused the change")
}

// A date that cannot be put back is tried after the answers' delays, not at
// every pass, and given up after 7 days.
func TestAliasDatesRestoreDelays(t *testing.T) {
	t.Parallel()
	var series string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, _ = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.dropDate(t)
	var tries atomic.Int32
	a.hook(nil, func(r *http.Request) (*http.Response, error) {
		if a.isSync(r) {
			tries.Add(1)
			return protonSays(r, http.StatusInternalServerError, 0), nil
		}
		return nil, nil
	})
	a.pass(t, 10*time.Second)
	for i, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour} {
		a.pass(t, wait-time.Second)
		if n := int(tries.Load()); n != i+1 {
			t.Fatalf("%d writes a second before the delay of %v, want %d", n, wait, i+1)
		}
		a.pass(t, time.Second)
		if n := int(tries.Load()); n != i+2 {
			t.Fatalf("%d writes after the delay of %v, want %d", n, wait, i+2)
		}
	}
	a.pass(t, 8*24*time.Hour) // the last try
	n := tries.Load()
	a.pass(t, 24*time.Hour)
	if tries.Load() != n {
		t.Error("the date is still tried after 8 days")
	}
	a.wantStarts(t, aliasUID, series)
}

// pcb away for 8 days after one failure still puts the date back.
func TestAliasDatesRestoreAfterALongAbsence(t *testing.T) {
	t.Parallel()
	later := aliasDay.AddDate(0, 1, 0)
	day2 := later.AddDate(0, 0, 1)
	date := icsTime(day2) + " at " + icsTime(day2.Add(5*time.Hour))
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Daily", start: later, rule: "FREQ=DAILY;COUNT=4"})
		a.mail(invite{title: "Daily", rid: day2, start: day2.Add(5 * time.Hour), seq: 1})
		a.mail(invite{title: "Daily renamed", start: later, rule: "FREQ=DAILY;COUNT=4", seq: 2})
	})
	a.dropDate(t)
	a.hook(nil, failing(http.StatusInternalServerError, a.isSync))
	a.pass(t, 10*time.Second)
	a.pass(t, 8*24*time.Hour)
	a.hook(nil, nil)
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(later), date)
}

// A new email of the series starts the delays again.
func TestAliasDatesRestoreDelaysStartAgain(t *testing.T) {
	t.Parallel()
	var series, date string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, date = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.dropDate(t)
	a.hook(nil, failing(http.StatusInternalServerError, a.isSync))
	a.pass(t, 10*time.Second)
	a.pass(t, 30*time.Second) // the next try is in 2 minutes
	a.hook(nil, nil)
	a.mail(invite{title: "Daily renamed again", rule: "FREQ=DAILY;COUNT=4", seq: 3})
	a.pass(t, 30*time.Second)
	a.wantStarts(t, aliasUID, series, date)
	a.dropDate(t)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, series, date)
}

// moveTo makes the person's move of the event to the calendar cal.
func (a *aliasRig) moveTo(t *testing.T, cal string, same protontest.Event) {
	t.Helper()
	a.dropEvent(t)
	a.f.AddEvent(cal, same)
}

// An event moved to a calendar whose rows the pass did not read is looked
// for at Proton before it is taken as deleted.
func TestAliasMoveTheCacheDoesNotShow(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (a *aliasRig, other string) {
		return newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
			other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
			a.mail(invite{title: "Kickoff"})
		}), other
	}
	moved := aliasDay.Add(time.Hour)
	followed := func(t *testing.T, a *aliasRig, other string) {
		t.Helper()
		a.wantStarts(t, aliasUID)
		if ev := a.event(t, aliasUID); ev.Deleted || ev.CalendarID != other {
			t.Errorf("deleted %v, in the other calendar %v; want it followed", ev.Deleted, ev.CalendarID == other)
		}
		a.cal = other
		a.wantStarts(t, aliasUID, icsTime(moved))
	}
	t.Run("moved during the reading", func(t *testing.T) {
		t.Parallel()
		a, other := setup(t)
		same := a.asStored(t)
		h := a.f.HoldNext(http.MethodGet, "/mail/v4/messages/"+a.mail(invite{title: "Kickoff moved", start: moved, seq: 1}))
		a.clk.advance(time.Minute)
		a.s.resume <- struct{}{}
		<-h.Reached()
		a.moveTo(t, other, same)
		h.Release()
		<-a.s.passes
		followed(t, a, other)
	})
	t.Run("the other calendar failed to sync", func(t *testing.T) {
		t.Parallel()
		a, other := setup(t)
		a.moveTo(t, other, a.asStored(t))
		a.mail(invite{title: "Kickoff moved", start: moved, seq: 1})
		a.hook(nil, failing(http.StatusBadRequest, func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, other+"/modelevents")
		}))
		a.clk.advance(time.Minute)
		a.s.resume <- struct{}{}
		<-a.s.passes
		followed(t, a, other)
	})
	t.Run("the other calendar cannot be read", func(t *testing.T) {
		t.Parallel()
		a, other := setup(t)
		a.moveTo(t, other, a.asStored(t))
		a.mail(invite{title: "Kickoff moved", start: moved, seq: 1})
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(r.URL.Path, other+"/modelevents"): // nor by the pass
				return protonSays(r, http.StatusBadRequest, 0), nil
			case strings.Contains(r.URL.Path, other+"/events") && r.URL.Query().Get("UID") == aliasUID:
				return protonSays(r, http.StatusInternalServerError, 0), nil
			}
			return nil, nil
		})
		a.clk.advance(time.Minute)
		a.s.resume <- struct{}{}
		<-a.s.passes
		if r := a.aliasLog(t).Retries; len(r) != 1 || r[0].Attempts != 1 || a.event(t, aliasUID).Deleted {
			t.Fatalf("to try again %+v, deleted %v; want the email to wait", r, a.event(t, aliasUID).Deleted)
		}
		a.hook(nil, nil)
		a.clk.advance(30 * time.Second)
		a.s.resume <- struct{}{}
		<-a.s.passes
		followed(t, a, other)
	})
}

// An event without a record, or whose write pcb could not confirm, is looked
// for at Proton too: another calendar may have it that the last pass could not
// read, and the event would then be in both.
func TestAliasNewEventAlreadyThereTheCacheDoesNotShow(t *testing.T) {
	t.Parallel()
	const there = "Kickoff: Ignored: the event was already in your calendar"
	setup := func(t *testing.T) (a *aliasRig, other string) {
		a = newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
			other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		})
		return a, other
	}
	// unsynced makes the passes miss what happens in the calendar id, and its
	// rows of the event unreadable when rows says so.
	unsynced := func(id string, rows bool) func(*http.Request) (*http.Response, error) {
		return failing(http.StatusBadRequest, func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, id+"/modelevents") || rows && strings.Contains(r.URL.Path, id+"/events") && r.URL.Query().Get("UID") == aliasUID
		})
	}
	pass := func(t *testing.T, a *aliasRig, d time.Duration) { // one that may not get through
		t.Helper()
		a.clk.advance(d)
		a.s.nextAny(t, false)
	}
	own := protontest.Event{UID: aliasUID, Start: aliasDay.Unix(), End: aliasDay.Unix() + 1800}
	t.Run("in a calendar that failed to sync", func(t *testing.T) {
		t.Parallel()
		a, other := setup(t)
		a.f.AddEvent(other, own)
		a.hook(nil, unsynced(other, false))
		a.mail(invite{title: "Kickoff"})
		pass(t, a, time.Minute)
		a.wantStarts(t, aliasUID)
		a.wantActivity(t, there)
	})
	t.Run("in a calendar that cannot be read", func(t *testing.T) {
		t.Parallel()
		a, other := setup(t)
		a.f.AddEvent(other, own)
		a.hook(nil, unsynced(other, true))
		a.mail(invite{title: "Kickoff"})
		pass(t, a, time.Minute)
		a.wantStarts(t, aliasUID)
		a.wantActivity(t)
		if r := a.aliasLog(t).Retries; len(r) != 1 || r[0].Attempts != 1 || !r[0].NextTry.Equal(a.clk.Now().Add(30*time.Second)) {
			t.Fatalf("to try again %+v; want the email, after 30 seconds", r)
		}
		a.hook(nil, nil)
		pass(t, a, 30*time.Second)
		a.wantStarts(t, aliasUID)
		a.wantActivity(t, there)
	})
	t.Run("moved there before its write was confirmed", func(t *testing.T) {
		t.Parallel()
		a, other := setup(t)
		a.lostWrite()
		a.mail(invite{title: "Kickoff"})
		a.pass(t, time.Minute)
		if !a.event(t, aliasUID).Adding() {
			t.Fatal("the scenario needs a record that saw no row")
		}
		a.f.DeleteEvent(a.cal, a.proton(t, aliasUID)[0].ID)
		a.f.AddEvent(other, protontest.Event{UID: aliasUID, Start: aliasDay.Unix(), End: aliasDay.Unix() + 1800, Card: card(aliasUID, "Kickoff", aliasDay.Unix(),
			"SEQUENCE:0", "ORGANIZER;CN=Organizer:mailto:"+aliasOrganizer, aliasGuestLine)})
		a.tr.set(a.roundTrip)
		a.hook(nil, unsynced(other, false))
		pass(t, a, time.Minute)
		a.wantStarts(t, aliasUID)
		if ev := a.event(t, aliasUID); ev.CalendarID != other || ev.Adding() {
			t.Errorf("the record %+v, want it to follow the event to the other calendar", ev)
		}
	})
}

// Of an event of single dates, one moved alone to another calendar is not a
// deleted one: its updates go there, the other date's stay.
func TestAliasSingleDateMovedAlone(t *testing.T) {
	t.Parallel()
	day2, day3 := aliasDay.AddDate(0, 0, 1), aliasDay.AddDate(0, 0, 2)
	at := func(day time.Time, h int) string {
		return icsTime(day) + " at " + icsTime(day.Add(time.Duration(h)*time.Hour))
	}
	var other string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.mail(invite{title: "A date", rid: day2, start: day2.Add(time.Hour)})
	})
	same := a.asStored(t)
	same.Start, same.End = day2.Add(time.Hour).Unix(), day2.Add(90*time.Minute).Unix()
	rid := day2.Unix()
	same.RecurrenceID = &rid
	a.mail(invite{title: "Another date", rid: day3, start: day3.Add(time.Hour)})
	a.pass(t, time.Minute)
	a.dropDate(t) // the first one
	a.f.AddEvent(other, same)
	a.wantStarts(t, aliasUID, at(day3, 1))

	a.mail(invite{title: "Another date", rid: day3, start: day3.Add(2 * time.Hour), seq: 1})
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, at(day3, 1))
	if d := a.event(t, aliasUID).DeletedDates; len(d) != 0 {
		t.Errorf("dates taken as deleted before the write: %v", d)
	}
	a.pass(t, 30*time.Second)
	a.wantStarts(t, aliasUID, at(day3, 2))
	if d := a.event(t, aliasUID).DeletedDates; len(d) != 0 {
		t.Errorf("dates taken as deleted: %v", d)
	}
	a.mail(invite{title: "A date", rid: day2, start: day2.Add(2 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, at(day3, 2))
	home := a.cal
	a.cal = other
	a.wantStarts(t, aliasUID, at(day2, 2))
	a.cal = home
	if d := a.event(t, aliasUID).DeletedDates; len(d) != 0 {
		t.Errorf("dates taken as deleted: %v", d)
	}
}

// seriesWithDate is one email holding a daily series and its second date,
// moved by 5 hours.
func (a *aliasRig) seriesWithDate() {
	day2 := aliasDay.AddDate(0, 0, 1)
	series := a.ics(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4"})
	_, date, _ := strings.Cut(a.ics(invite{title: "Daily", rid: day2, start: day2.Add(5 * time.Hour)}), "BEGIN:VEVENT")
	a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: aliasReverse, Sender: aliasOrganizer,
		ICS: strings.Replace(series, "END:VCALENDAR\r\n", "BEGIN:VEVENT"+date, 1)})
}

// refuseEntry makes Proton refuse the nth entry written, from 1.
func refuseEntry(nth int32) protontest.Options {
	var n atomic.Int32
	return protontest.Options{Write: protontest.WriteOptions{Lab: func(string, bool) protontest.LabAnswer {
		if n.Add(1) == nth {
			return protontest.LabAnswer{Code: 2001}
		}
		return protontest.LabAnswer{}
	}}}
}

// A write refused in part: the record keeps what landed, so that the event
// the person deletes then stays deleted.
func TestAliasRefusedInPart(t *testing.T) {
	t.Parallel()
	day2 := aliasDay.AddDate(0, 0, 1)
	a := newAliasRig(t, refuseEntry(2), func(a *aliasRig) { a.seriesWithDate() })
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantActivity(t, "Daily: Ignored: Proton Calendar refused the change")
	ev := a.event(t, aliasUID)
	if ev.Series == nil || ev.Series.Pending || len(ev.Dates) != 0 {
		t.Fatalf("series %+v, dates %v; want the series confirmed alone", ev.Series, ev.Dates)
	}
	// The date comes by a later email.
	a.mail(invite{title: "Daily", rid: day2, start: day2.Add(6 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay), icsTime(day2)+" at "+icsTime(day2.Add(6*time.Hour)))

	for _, r := range a.proton(t, aliasUID) {
		a.f.DeleteEvent(a.cal, r.ID)
	}
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID)
	if !a.event(t, aliasUID).Deleted {
		t.Error("the record does not say that the person deleted the event")
	}
}

// The other way round: the date landed, the series did not.
func TestAliasRefusedButADate(t *testing.T) {
	t.Parallel()
	day2 := aliasDay.AddDate(0, 0, 1)
	a := newAliasRig(t, refuseEntry(1), func(a *aliasRig) { a.seriesWithDate() })
	a.wantStarts(t, aliasUID, icsTime(day2)+" at "+icsTime(day2.Add(5*time.Hour)))
	if ev := a.event(t, aliasUID); ev.Series != nil || len(ev.Dates) != 1 || ev.Adding() {
		t.Fatalf("series %+v, dates %v; want the date confirmed alone", ev.Series, ev.Dates)
	}
	a.dropDate(t)
	a.mail(invite{title: "Daily", rid: day2, start: day2.Add(6 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID)
}

// What Proton holds must be known before a refused email ends.
func TestAliasRefusedWaitsForWhatLanded(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, refuseEntry(2), nil)
	var down atomic.Bool
	a.hook(nil, func(r *http.Request) (*http.Response, error) {
		if down.Load() && r.Method == http.MethodGet && r.URL.Path == "/calendar/v1" {
			return protonSays(r, http.StatusInternalServerError, 0), nil
		}
		if a.isSync(r) {
			down.Store(true)
		}
		return nil, nil
	})
	a.seriesWithDate()
	a.pass(t, time.Minute)
	a.wantActivity(t)
	if r := a.aliasLog(t).Retries; len(r) != 1 || r[0].Attempts != 1 {
		t.Fatalf("to try again %+v, want the refused email", r)
	}
	a.hook(nil, nil)
	a.pass(t, 30*time.Second)
	if ev := a.event(t, aliasUID); ev.Series == nil || ev.Series.Pending {
		t.Errorf("series %+v, want it confirmed", ev.Series)
	}
}

// The write landed, its confirmation was lost and the person deleted the
// email: the event's record is made from its row.
func TestAliasLandedThenEmailDeleted(t *testing.T) {
	t.Parallel()
	var id string
	var lost atomic.Bool
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		id = a.mail(invite{title: "Kickoff"})
		a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
			if a.isSync(r) {
				if res, err := send(); err == nil {
					_ = res.Body.Close()
				}
				lost.Store(true)
				return nil, errReset
			}
			if lost.Load() && a.isReadBack(r) {
				return nil, errReset
			}
			return send()
		})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if !a.event(t, aliasUID).Adding() {
		t.Fatal("the scenario needs a record that saw no row")
	}
	a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if isRead(id)(r) {
			return protonSays(r, http.StatusUnprocessableEntity, 2501), nil
		}
		return send()
	})
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); ev.Adding() {
		t.Fatalf("record %+v, want the event confirmed", ev)
	}
	a.dropEvent(t)
	a.mail(invite{title: "Kickoff moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID)
}

// A listing that the time limit cuts goes on where it stopped, a minute
// later, and ends; it stays the first reading's, which adopts.
func TestAliasLongListingGoesOn(t *testing.T) {
	t.Parallel()
	const late = "late@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mailAt(invite{uid: late, title: "Late"}, t0.Add(-time.Hour))
	})
	a.stop(t)
	if err := a.aliases().Wipe(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Three calls' worth: an invitation, 2100 other emails, the late one.
	start := t0.AddDate(0, 0, -20)
	a.mailAt(invite{title: "Kickoff"}, start)
	var at []time.Time
	for i := range 2100 {
		at = append(at, start.Add(time.Duration(i+1)*time.Minute))
	}
	a.f.AddOtherMail(a.f.Username, at...)
	a.reopen(t)
	a.wire()
	var (
		cut    atomic.Value
		mu     sync.Mutex
		begins []string // of each call
		pages  int
	)
	a.svc.SetAliasTimer(func(_ time.Duration, c func()) { cut.Store(c) })
	a.hook(nil, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/mail/v4/messages" {
			return nil, nil
		}
		mu.Lock()
		defer mu.Unlock()
		q := r.URL.Query()
		if pages++; q.Get("Page") == "0" {
			begins = append(begins, q.Get("Begin"))
		}
		if len(begins) == 2 && q.Get("Page") == "10" { // in the second call
			cut.Load().(func())()
		}
		return nil, nil
	})
	a.run(t)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if pages != 31 {
		t.Fatalf("%d pages listed, want the first call's 20 and 11 of the second", pages)
	}
	a.pass(t, 59*time.Second)
	if pages != 31 {
		t.Errorf("the mailbox is listed again within a minute of a call that failed")
	}
	a.pass(t, time.Second)
	if got := begins; len(got) != 4 || got[2] != got[1] || got[1] <= got[0] || got[3] <= got[2] {
		t.Fatalf("calls began at %v; want the cut one again, then the third", got)
	}
	if ev := a.event(t, late); ev.Adding() {
		t.Error("the event already there is not adopted")
	}
	log := a.aliasLog(t)
	if !log.Next.IsZero() || log.Adopting || !log.Position.Equal(t0.Add(-time.Hour)) {
		t.Errorf("next %v, adopting %v, position %v; want the listing ended", log.Next, log.Adopting, log.Position)
	}
	n := a.listings()
	a.pass(t, 59*time.Second)
	if a.listings() != n {
		t.Error("the mailbox is listed again within a minute of the listing's end")
	}
	a.pass(t, time.Second)
	if a.listings() != n+1 {
		t.Errorf("%d pages listed a minute later, want 1", a.listings()-n)
	}
}

// More than a whole call within one second, already behind the position:
// the listing gets past it.
func TestAliasListingGetsPastOneSecond(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.f.AddOtherMail(a.f.Username, slices.Repeat([]time.Time{t0.Add(-time.Minute)}, 1100)...)
		a.mailAt(invite{title: "Kickoff"}, t0)
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.mail(invite{uid: "second@example.org", title: "Second"})
	a.pass(t, time.Minute)
	a.wantStarts(t, "second@example.org", icsTime(aliasDay))
	a.wantActivity(t, "Kickoff: Added from your alias", "Second: Added from your alias")
}

// Turned off in the middle of a reading, pcb opens no other email and
// writes nothing; on again, it goes on.
func TestAliasSwitchOffDuringTheReading(t *testing.T) {
	t.Parallel()
	const second = "second@example.org"
	a := newAliasRig(t, protontest.Options{}, nil)
	h := a.f.HoldNext(http.MethodGet, "/mail/v4/messages/"+a.mail(invite{title: "Kickoff"}))
	a.mail(invite{uid: second, title: "Second"})
	a.clk.advance(time.Minute)
	a.s.resume <- struct{}{}
	<-h.Reached()
	a.setSwitch(t, false)
	h.Release()
	<-a.s.passes
	if n := a.sendCalls(); n != 0 {
		t.Errorf("%d writes with the switch off", n)
	}
	if n := a.opened(); n != 1 {
		t.Errorf("%d messages opened, want the first alone", n)
	}
	a.setSwitch(t, true)
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantStarts(t, second, icsTime(aliasDay))
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("still to try again: %+v", r)
	}
}

// Neither does it put back a date.
func TestAliasSwitchOffDuringTheRestore(t *testing.T) {
	t.Parallel()
	var series, date string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { series, date = a.movedDate(t) })
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.dropDate(t)
	a.hook(nil, func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("UID") == aliasUID { // its rows, read before the write
			a.setSwitch(t, false)
		}
		return nil, nil
	})
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, series)
	a.hook(nil, nil)
	a.setSwitch(t, true)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, series, date)
}

// An email whose read never ends shows in Health, from the first time.
func TestAliasHangingReadIsAFailure(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, nil)
	id := a.mail(invite{title: "Kickoff"})
	var since time.Time
	for i, wait := range []time.Duration{time.Minute, time.Minute, 2 * time.Minute} {
		h := a.f.HoldNext(http.MethodGet, "/mail/v4/messages/"+id)
		a.svc.SetAliasTimer(func(_ time.Duration, cut func()) {
			go func() {
				select {
				case <-h.Reached():
					cut()
				case <-t.Context().Done():
				}
			}()
		})
		a.pass(t, wait)
		h.Release()
		if i == 0 {
			since = a.clk.Now()
		}
		if s := a.health(t).AliasMailFailingSince; s == nil || !s.Equal(since) {
			t.Fatalf("after %d cut reads: failing since %v, want %v", i+1, s, since)
		}
	}
	// A reading that ends before the email it waits for clears nothing.
	a.svc.SetAliasTimer(func(time.Duration, func()) {})
	a.mailAt(invite{uid: "earlier@example.org", title: "Earlier"}, t0.Add(-time.Hour))
	a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusTooManyRequests, 0, 300)
	a.pass(t, 10*time.Minute)
	if s := a.health(t).AliasMailFailingSince; s == nil || !s.Equal(since) {
		t.Errorf("failing since %v, want %v", s, since)
	}
	a.pass(t, 5*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if s := a.health(t).AliasMailFailingSince; s != nil {
		t.Errorf("failing since %v after it was read", s)
	}
}

// Away for days after a few failures, pcb still tries: 7 days alone do not
// give an email up, read or written.
func TestAliasGivenUpAfterSixTriesToo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fail func(a *aliasRig, id string) func(*http.Request) bool
		over string
	}{
		"read":  {func(_ *aliasRig, id string) func(*http.Request) bool { return isRead(id) }, "(no title): Ignored: the email holds no invitation pcb can read"},
		"write": {func(a *aliasRig, _ string) func(*http.Request) bool { return a.isSync }, "Kickoff: Ignored: Proton Calendar refused the change"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
				a.hook(nil, failing(http.StatusServiceUnavailable, tc.fail(a, a.mail(invite{title: "Kickoff", start: aliasDay.AddDate(0, 1, 0)}))))
			})
			for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 8 * 24 * time.Hour, time.Hour} {
				a.pass(t, wait)
				log := a.aliasLog(t)
				if n := len(log.Retries); n != 1 && log.Stopped.MessageID == "" {
					t.Fatalf("the email is given up after %d failures", i+2)
				}
			}
			a.wantActivity(t)
			a.pass(t, time.Hour)
			a.wantActivity(t, tc.over)
			if r := a.aliasLog(t).Retries; len(r) != 0 {
				t.Errorf("still to try again: %+v", r)
			}
		})
	}
}

// Updates take no place among the 20 new events an hour.
func TestAliasUpdatesAreNotNewEvents(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mail(invite{title: "Kickoff"})
		for i := range 20 {
			a.mail(invite{title: "Kickoff", start: aliasDay.Add(time.Duration(i+1) * time.Minute), seq: i + 1})
		}
		a.mail(invite{uid: "second@example.org", title: "Second"})
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(20*time.Minute)))
	a.wantStarts(t, "second@example.org", icsTime(aliasDay))
}

// Slow pages: each reading takes what its time allows, and the listing ends
// over several of them, each email handled once.
func TestAliasSlowListingEnds(t *testing.T) {
	t.Parallel()
	uids := []string{"one@example.org", "two@example.org", "three@example.org"}
	const page = 12 * time.Second
	var (
		mu      sync.Mutex
		elapsed time.Duration // in the reading
		cut     func()
		pages   int
	)
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		start := t0.AddDate(0, 0, -10)
		var at []time.Time
		for i := range 270 { // 6 pages with the invitations
			at = append(at, start.Add(time.Duration(i)*time.Minute))
		}
		a.f.AddOtherMail(a.f.Username, at...)
		for i, uid := range uids {
			a.mailAt(invite{uid: uid, title: uid}, start.Add(time.Duration(i)*130*time.Minute+time.Second))
		}
		a.svc.SetAliasTimer(func(_ time.Duration, c func()) {
			mu.Lock()
			defer mu.Unlock()
			elapsed, cut = 0, c
		})
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/mail/v4/messages" {
				return nil, nil
			}
			mu.Lock()
			defer mu.Unlock()
			pages++
			a.clk.advance(page)
			if elapsed += page; elapsed > 30*time.Second {
				cut()
				return nil, r.Context().Err()
			}
			return nil, nil
		})
	})
	if len(a.proton(t, uids[0])) != 1 || !a.aliasLog(t).Adopting {
		t.Fatal("the first reading handled no email, or listed everything")
	}
	readings := 1
	for ; !a.aliasLog(t).Next.IsZero() && readings < 10; readings++ {
		a.pass(t, time.Minute)
	}
	if readings < 2 || readings == 10 {
		t.Errorf("the listing took %d readings, want a few", readings)
	}
	for _, uid := range uids {
		a.wantStarts(t, uid, icsTime(aliasDay))
	}
	a.wantActivity(t, uids[0]+": Added from your alias", uids[1]+": Added from your alias", uids[2]+": Added from your alias")
	if o, n := a.opened(), a.sendCalls(); o != 3 || n != 3 {
		t.Errorf("%d messages opened, %d writes; want each email once", o, n)
	}
}

// Time spent on the emails, not on the listing: the rest goes on at the
// next pass, when the mailbox has more.
func TestAliasReadingGoesOnAtOnce(t *testing.T) {
	t.Parallel()
	const second = "second@example.org"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		start := t0.AddDate(0, 0, -10)
		a.mailAt(invite{title: "Kickoff"}, start)
		a.mailAt(invite{uid: second, title: "Second"}, start.Add(time.Second))
		a.f.AddOtherMail(a.f.Username, slices.Repeat([]time.Time{start.Add(time.Minute)}, 1000)...)
		var cut atomic.Value
		var once sync.Once
		a.svc.SetAliasTimer(func(_ time.Duration, c func()) { cut.Store(c) })
		a.hook(nil, func(r *http.Request) (*http.Response, error) {
			if a.isSync(r) { // the first email's write
				once.Do(cut.Load().(func()))
			}
			return nil, nil
		})
	})
	a.wantStarts(t, second)
	a.pass(t, time.Second)
	a.wantStarts(t, second, icsTime(aliasDay))
}

// unreadableByUID makes cal fail each read of the event's rows, and no
// other call; it counts them.
func (a *aliasRig) unreadableByUID(cal string, also func(*http.Request) *http.Response) *atomic.Int32 {
	var n atomic.Int32
	a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if strings.Contains(r.URL.Path, cal+"/events") && r.URL.Query().Get("UID") == aliasUID {
			n.Add(1)
			return protonSays(r, http.StatusBadRequest, 0), nil
		}
		if also != nil {
			if res := also(r); res != nil {
				return res, nil
			}
		}
		return send()
	})
	return &n
}

// A refused event while another calendar cannot be read any more: the change is
// not sent again, and the email ends all the same.
func TestAliasRefusedWhileACalendarCannotBeRead(t *testing.T) {
	t.Parallel()
	later := aliasDay.AddDate(0, 1, 0)
	var other string
	a := newAliasRig(t, refuseEntry(1), func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
			if a.isSync(r) { // the change Proton refuses: read until then
				defer a.unreadableByUID(other, nil)
			}
			return send()
		})
		a.mail(invite{title: "Kickoff", start: later})
		a.mail(invite{title: "Kickoff later", start: later.Add(time.Hour), seq: 1})
	})
	for _, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 6 * 24 * time.Hour} {
		a.pass(t, wait)
	}
	if n := a.sendCalls(); n != 1 {
		t.Errorf("the refused change was sent %d times, want once", n)
	}
	a.wantActivity(t)
	a.wantStarts(t, aliasUID)
	a.pass(t, 24*time.Hour)
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change")
	a.tr.set(a.roundTrip)
	a.pass(t, time.Minute)
	a.wantActivity(t, "Kickoff: Ignored: Proton Calendar refused the change", "Kickoff later: Added from your alias")
	a.wantStarts(t, aliasUID, icsTime(later.Add(time.Hour)))
	if r := a.aliasLog(t).Retries; len(r) != 0 {
		t.Errorf("still to try again: %+v", r)
	}
}

// What landed of an event whose email is gone is read after the answers'
// delays, and not for ever.
func TestAliasLeftRecordIsReadWithDelays(t *testing.T) {
	t.Parallel()
	later := aliasDay.AddDate(0, 1, 0)
	var other, id string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
		id = a.mail(invite{title: "Kickoff", start: later})
	})
	reads := a.unreadableByUID(other, func(r *http.Request) *http.Response {
		if isRead(id)(r) {
			return protonSays(r, http.StatusUnprocessableEntity, 2501)
		}
		return nil
	})
	for range 60 {
		a.pass(t, time.Minute)
	}
	// At 1, 2, 4 and 14 minutes; the next one at 74.
	if n := reads.Load(); n != 4 {
		t.Errorf("%d reads in an hour, want 4", n)
	}
	if !a.event(t, aliasUID).Adding() {
		t.Fatal("the scenario needs a record that saw no row")
	}
	for _, wait := range []time.Duration{time.Hour, time.Hour, 7 * 24 * time.Hour} {
		a.pass(t, wait)
	}
	if ev := a.aliasLog(t).Events; len(ev) != 0 {
		t.Errorf("records %+v after 7 days, want none", ev)
	}
	n := reads.Load()
	a.pass(t, 24*time.Hour)
	if reads.Load() != n {
		t.Error("the event is still read after its record went")
	}
}

// activity is the activity's lines, oldest first.
func (a *aliasRig) activity(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, e := range a.answerLog(t).Activity {
		out = append(out, service.ActivityText(e))
	}
	return out
}

// An organizer's change to a date the person moved alone to another calendar
// is not applied, and says so once; one to another date, or a restore, does
// not; the same email that updates the series shows its own activity too.
func TestAliasMovedDateChangeIsSaid(t *testing.T) {
	t.Parallel()
	day2, day3 := aliasDay.AddDate(0, 0, 1), aliasDay.AddDate(0, 0, 2)
	at := func(day time.Time) string { return icsTime(day) + " at " + icsTime(day.Add(time.Hour)) }
	var other, first string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		first = a.ics(invite{title: "A date", rid: day2, start: day2.Add(time.Hour), seq: 2})
		a.forward(first)
	})
	same := a.asStored(t)
	same.Start, same.End = day2.Add(time.Hour).Unix(), day2.Add(90*time.Minute).Unix()
	rid := day2.Unix()
	same.RecurrenceID = &rid
	a.mail(invite{title: "Another date", rid: day3, start: day3.Add(time.Hour)})
	a.pass(t, time.Minute)
	a.dropDate(t)
	a.f.AddEvent(other, same)
	a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4", seq: 1})
	a.pass(t, time.Minute)
	before := a.activity(t)
	const said = "Ignored: you moved this date to another calendar"
	since := func() []string { return a.activity(t)[len(before):] }

	// Another date: nothing to say of the moved one.
	a.mail(invite{title: "Third", rid: day3, start: day3.Add(2 * time.Hour), seq: 3})
	a.pass(t, time.Minute)
	if got, want := since(), []string{"Third: Updated by the organizer"}; !slices.Equal(got, want) {
		t.Fatalf("activity %q, want %q", got, want)
	}
	before = a.activity(t)

	// The moved date: not applied, said once.
	a.mail(invite{title: "Second", rid: day2, start: day2.Add(2 * time.Hour), seq: 3})
	a.pass(t, time.Minute)
	if got, want := since(), []string{"Second: " + said}; !slices.Equal(got, want) {
		t.Fatalf("activity %q, want %q", got, want)
	}
	home := a.cal
	a.cal = other
	a.wantStarts(t, aliasUID, at(day2))
	a.cal = home
	// No restore says it again.
	a.pass(t, 11*time.Minute)
	if got := since(); len(got) != 1 {
		t.Errorf("activity %q after the passes, want the one", got)
	}
	// Nor do emails that change nothing of that date: an older SEQUENCE, the
	// version applied.
	for name, ics := range map[string]string{
		"older":   a.ics(invite{title: "Older", rid: day2, start: day2.Add(4 * time.Hour), seq: 1}),
		"applied": first,
	} {
		opened := a.opened()
		a.forward(ics)
		a.pass(t, time.Minute)
		if a.opened() != opened+1 {
			t.Fatalf("%s: the email was not read", name)
		}
		if got := since(); len(got) != 1 {
			t.Errorf("%s: activity %q, want the one", name, got)
		}
	}
	before = a.activity(t)

	// One email: the series and the moved date.
	date := a.ics(invite{title: "Both", rid: day2, start: day2.Add(3 * time.Hour), seq: 4})
	a.mail(invite{title: "Both", rule: "FREQ=DAILY;COUNT=4", seq: 4, extra: beside(date)})
	a.pass(t, time.Minute)
	if got, want := since(), []string{"Both: Updated by the organizer", "Both: " + said}; !slices.Equal(got, want) {
		t.Fatalf("activity %q, want %q", got, want)
	}
}

// beside is the extra of an invite whose file also holds the VEVENT of ics.
func beside(ics string) []string {
	lines := strings.Split(ics, "\r\n")
	return append([]string{"END:VEVENT"}, lines[slices.Index(lines, "BEGIN:VEVENT"):slices.Index(lines, "END:VEVENT")]...)
}

// The change ignored while a date was in another calendar is not the one
// applied: once the date is there no more, an email of the series that holds
// it, unchanged, applies it.
func TestAliasIgnoredChangeIsAppliedLater(t *testing.T) {
	t.Parallel()
	day2, day3 := aliasDay.AddDate(0, 0, 1), aliasDay.AddDate(0, 0, 2) // day3 keeps the event at home
	at := func(day time.Time, hours int) string {
		return icsTime(day) + " at " + icsTime(day.Add(time.Duration(hours)*time.Hour))
	}
	for name, method := range map[string]string{"moved": "REQUEST", "cancelled": "CANCEL"} {
		for _, back := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, back %v", name, back), func(t *testing.T) {
				t.Parallel()
				a, other := datesRig(t, day2, day3)
				home := a.cal
				a.moveDate(t, other, day2, day2.Add(time.Hour))
				a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4", seq: 1})
				a.pass(t, time.Minute)
				change := a.ics(invite{title: "A date", method: method, rid: day2, start: day2.Add(5 * time.Hour), seq: 3})
				a.forward(change)
				a.pass(t, time.Minute)
				if got := a.activity(t); got[len(got)-1] != "A date: Ignored: you moved this date to another calendar" {
					t.Fatalf("activity %q; the scenario needs the change ignored", got)
				}
				a.wantStarts(t, aliasUID, icsTime(aliasDay), at(day3, 1))

				a.cal = other
				if back {
					a.moveDate(t, home, day2, day2.Add(time.Hour))
				} else {
					a.deleteDate(t, day2)
				}
				a.cal = home
				a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 1, extra: beside(change)})
				a.pass(t, time.Minute)
				if method == "REQUEST" {
					a.wantStarts(t, aliasUID, icsTime(aliasDay), at(day2, 5), at(day3, 1))
				}
				want := strings.Count(change, "STATUS:CANCELLED")
				if n := strings.Count(a.dav(t, home, aliasUID), "STATUS:CANCELLED"); n != want {
					t.Errorf("%d cancelled dates served, want %d", n, want)
				}
			})
		}
	}
}

// A single date the person moved alone to another calendar is not put back
// beside the series the organizer then invites to, nor by its next email.
func TestAliasDateElsewhereIsNotRestored(t *testing.T) {
	t.Parallel()
	day2, day3 := aliasDay.AddDate(0, 0, 1), aliasDay.AddDate(0, 0, 2)
	at := func(day time.Time) string { return icsTime(day) + " at " + icsTime(day.Add(time.Hour)) }
	var other string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.mail(invite{title: "A date", rid: day2, start: day2.Add(time.Hour)})
	})
	same := a.asStored(t)
	same.Start, same.End = day2.Add(time.Hour).Unix(), day2.Add(90*time.Minute).Unix()
	rid := day2.Unix()
	same.RecurrenceID = &rid
	a.mail(invite{title: "Another date", rid: day3, start: day3.Add(time.Hour)})
	a.pass(t, time.Minute)
	a.dropDate(t) // the first one
	a.f.AddEvent(other, same)
	a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4", seq: 1})
	a.pass(t, time.Minute)
	want := []string{icsTime(aliasDay), at(day3)}
	a.wantStarts(t, aliasUID, want...)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, want...)
	// The other date, which Proton deletes, still comes back.
	a.dropDate(t)
	a.pass(t, 10*time.Second)
	a.wantStarts(t, aliasUID, want...)
	if d := a.event(t, aliasUID).DeletedDates; len(d) != 0 {
		t.Errorf("the restore took dates as deleted: %v", d)
	}
	a.mail(invite{title: "Daily renamed", rule: "FREQ=DAILY;COUNT=4", seq: 2})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, want...)
	// The cache shows where the date is: nothing to ask of Proton.
	a.pass(t, 10*time.Second)
	reads := a.f.Calls(http.MethodGet, "/calendar/v1/"+other+"/events")
	a.pass(t, 10*time.Second)
	if n := a.f.Calls(http.MethodGet, "/calendar/v1/"+other+"/events"); n != reads {
		t.Errorf("the other calendar is read %d times by a pass without email", n-reads)
	}
	// The series stays the event's: an email of that date deletes nothing.
	a.mail(invite{title: "A date", rid: day2, start: day2.Add(2 * time.Hour), seq: 3})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, want...)
	if ev := a.event(t, aliasUID); ev.Deleted || ev.CalendarID != a.cal {
		t.Errorf("deleted %v, in its calendar %v; want the series kept", ev.Deleted, ev.CalendarID == a.cal)
	}
	a.pass(t, 11*time.Minute)
	a.wantStarts(t, aliasUID, want...)
	a.cal = other
	a.wantStarts(t, aliasUID, at(day2))
}

// moveDate makes the person's move of the single date rid, whose row starts
// at start, to the calendar cal.
func (a *aliasRig) moveDate(t *testing.T, cal string, rid, start time.Time) {
	t.Helper()
	same := a.asStored(t)
	id := rid.Unix()
	same.RecurrenceID, same.Start, same.End = &id, start.Unix(), start.Add(30*time.Minute).Unix()
	a.deleteDate(t, rid)
	a.f.AddEvent(cal, same)
}

// deleteDate deletes the row of the single date rid.
func (a *aliasRig) deleteDate(t *testing.T, rid time.Time) {
	t.Helper()
	for _, r := range a.proton(t, aliasUID) {
		if r.RecurrenceID != nil && *r.RecurrenceID == rid.Unix() {
			a.f.DeleteEvent(a.cal, r.ID)
			return
		}
	}
	t.Fatalf("no row of the date %v", rid)
}

// datesRig has an event of the single dates days alone, each moved by an
// hour, and another calendar.
func datesRig(t *testing.T, days ...time.Time) (a *aliasRig, other string) {
	t.Helper()
	a = newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		for _, d := range days {
			a.mail(invite{title: "A date", rid: d, start: d.Add(time.Hour)})
		}
	})
	return a, other
}

// A date the person deleted, then has in another calendar, is recorded as
// deleted once, however many emails come; one about that date, deleted and
// nowhere else, shows nothing.
func TestAliasDeletedDateIsRecordedOnce(t *testing.T) {
	t.Parallel()
	day2, day3, day4 := aliasDay.AddDate(0, 0, 1), aliasDay.AddDate(0, 0, 2), aliasDay.AddDate(0, 0, 3)
	a, other := datesRig(t, day2, day3, day4)
	a.deleteDate(t, day2)
	a.mail(invite{title: "A date", rid: day4, start: day4.Add(2 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	want := []int64{day2.Unix()}
	if d := a.event(t, aliasUID).DeletedDates; !slices.Equal(d, want) {
		t.Fatalf("deleted dates %v, want %v", d, want)
	}
	before, opened := a.activity(t), a.opened()
	a.mail(invite{title: "A date", rid: day2, start: day2.Add(5 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	if a.opened() == opened {
		t.Fatal("the email about the deleted date was not read")
	}
	if got := a.activity(t); !slices.Equal(got, before) {
		t.Errorf("activity %q, want nothing about a deleted date after %q", got, before)
	}
	again := a.asStored(t)
	again.RecurrenceID, again.Start, again.End = &want[0], day2.Unix(), day2.Unix()+1800
	a.f.AddEvent(other, again)
	a.moveDate(t, other, day3, day3.Add(time.Hour)) // what makes pcb look there
	for seq := 2; seq <= 3; seq++ {
		a.mail(invite{title: "A date", rid: day4, start: day4.Add(time.Duration(seq+1) * time.Hour), seq: seq})
		a.pass(t, time.Minute)
	}
	if d := a.event(t, aliasUID).DeletedDates; !slices.Equal(d, want) {
		t.Errorf("deleted dates %v, want %v", d, want)
	}
}

// The record lasts as long as the latest date, be it in another calendar.
func TestAliasRecordLastsAsItsDateElsewhere(t *testing.T) {
	t.Parallel()
	day2, far := aliasDay.AddDate(0, 0, 1), aliasDay.AddDate(0, 0, 60)
	a, other := datesRig(t, day2, far)
	a.moveDate(t, other, far, far.Add(time.Hour))
	a.mail(invite{title: "A date", rid: day2, start: day2.Add(2 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	if got, want := a.event(t, aliasUID).Ends, far.Add(90*time.Minute); !got.Equal(want) {
		t.Errorf("the record ends %v, want %v", got, want)
	}
	a.pass(t, day2.AddDate(0, 0, 40).Sub(a.clk.Now())) // past the 30 days of the first one
	a.mail(invite{title: "A date", rid: far, start: far.Add(3 * time.Hour), seq: 1})
	a.pass(t, time.Minute)
	a.cal = other
	a.wantStarts(t, aliasUID, icsTime(far)+" at "+icsTime(far.Add(3*time.Hour)))
}

// A late email about a moved date, older than the cancellation of the whole
// series, changes nothing: there is nothing to say.
func TestAliasStaleEmailOfAMovedDateIsSilent(t *testing.T) {
	t.Parallel()
	day2 := aliasDay.AddDate(0, 0, 1)
	day3 := aliasDay.AddDate(0, 0, 2)
	a, other := datesRig(t, day2, day3)
	a.moveDate(t, other, day2, day2.Add(time.Hour))
	a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4", seq: 1})
	a.pass(t, time.Minute)
	late := a.ics(invite{title: "A date", rid: day2, start: day2.Add(4 * time.Hour), seq: 2})
	a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4", seq: 3, method: "CANCEL"})
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); ev.Series == nil || !ev.Series.Cancelled || len(ev.Dates) != 2 {
		t.Fatalf("series %+v, %d dates; the scenario needs it cancelled with both dates known", ev.Series, len(ev.Dates))
	}
	before, opened := a.activity(t), a.opened()
	a.forward(late)
	a.pass(t, time.Minute)
	if a.opened() != opened+1 {
		t.Fatal("the late email was not read")
	}
	if got := a.activity(t); !slices.Equal(got, before) {
		t.Errorf("activity %q, want nothing after %q", got, before)
	}
}

// lostWrite makes the writes land without pcb seeing it: their answers and
// their read-backs are lost.
func (a *aliasRig) lostWrite() {
	var lost atomic.Bool
	a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if a.isSync(r) {
			if res, err := send(); err == nil {
				_ = res.Body.Close()
			}
			lost.Store(true)
			return nil, errReset
		}
		if lost.Load() && a.isReadBack(r) {
			return nil, errReset
		}
		return send()
	})
}

// mailGone makes Proton answer that every message is gone.
func mailGone(r *http.Request) *http.Response {
	if strings.HasPrefix(r.URL.Path, "/mail/v4/messages/") {
		return protonSays(r, http.StatusUnprocessableEntity, 2501)
	}
	return nil
}

// Settled at last, a record keeps nothing of the tries that failed: the
// restore of its dates would wait for them.
func TestAliasSettledRecordForgetsItsFailures(t *testing.T) {
	t.Parallel()
	var other string
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		other = a.f.AddCalendar(a.f.Username, protontest.Calendar{Name: "Home"})
		a.mail(invite{title: "Kickoff"})
		a.lostWrite()
	})
	a.unreadableByUID(other, mailGone)
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); !ev.Adding() || ev.Tries != 1 || ev.NextTry.IsZero() || ev.Since.IsZero() {
		t.Fatalf("adding %v, tries %d; the scenario needs a record that could not be settled", ev.Adding(), ev.Tries)
	}
	a.tr.set(nil)
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); ev.Adding() || ev.Tries != 0 || !ev.NextTry.IsZero() || !ev.Since.IsZero() {
		t.Errorf("adding %v, tries %d since %v, next %v; want it settled, and none", ev.Adding(), ev.Tries, ev.Since, ev.NextTry)
	}
}

// A date Proton refused is not sent by the restore while the record still
// waits to be settled.
func TestAliasUnsettledRecordRestoresNothing(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, refuseEntry(2), func(a *aliasRig) {
		a.seriesWithDate()
		a.lostWrite()
	})
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if res := mailGone(r); res != nil {
			return res, nil
		}
		return send()
	})
	// The email is done with; the next listing, at the minute, settles.
	a.pass(t, 30*time.Second)
	if ev := a.event(t, aliasUID); ev.RestoreUntil.IsZero() || len(a.aliasLog(t).Retries) != 0 {
		t.Fatalf("restore until %v, to try again %v; the scenario needs a record left with dates", ev.RestoreUntil, a.aliasLog(t).Retries)
	}
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.pass(t, 30*time.Second)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	if ev := a.event(t, aliasUID); ev.Adding() || len(ev.Dates) != 0 {
		t.Errorf("adding %v, dates %v; want the series alone", ev.Adding(), ev.Dates)
	}
}

// A listing to go on whose first call fails is asked again a minute later,
// not at the next pass.
func TestAliasUnfinishedListingFailsWithSpacing(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		at := t0.AddDate(0, 0, -1)
		if err := a.aliases().Update(t.Context(), func(l *store.AliasLog) error { l.Position, l.Next = at, at; return nil }); err != nil {
			t.Fatal(err)
		}
		a.hook(nil, failing(http.StatusServiceUnavailable, func(r *http.Request) bool { return r.URL.Path == "/mail/v4/messages" }))
		a.mail(invite{title: "Kickoff"})
	})
	if a.health(t).AliasMailFailingSince == nil {
		t.Fatal("the scenario needs a listing that failed")
	}
	a.hook(nil, nil)
	a.pass(t, 59*time.Second)
	if n := a.listings(); n != 0 {
		t.Errorf("the mailbox is listed again within a minute, %d times", n)
	}
	a.pass(t, time.Second)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
}
