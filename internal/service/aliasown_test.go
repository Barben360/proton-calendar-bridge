package service_test

// The alias is the person, for its event only (design 2026-12-16 §6): what
// the agenda, free/busy and the principal say of an event pcb added for an
// alias.

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// mailAs forwards i with the alias's PARTSTAT already set to partstat, as
// Google does for an invitation the person answered.
func (a *aliasRig) mailAs(i invite, partstat string) {
	ics := strings.Replace(a.ics(i), "PARTSTAT=NEEDS-ACTION;RSVP=TRUE", "PARTSTAT="+partstat, 1)
	a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: aliasReverse, Sender: aliasOrganizer,
		Subject: "Invitation: " + i.title, ICS: ics})
}

// answers is the invitations of the rig's days, by title.
func answersOf(t *testing.T, svc service.Agenda) map[string]string {
	t.Helper()
	got := map[string]string{}
	req := service.OccurrencesRequest{From: aliasDay.Add(-day * time.Second), To: aliasDay.Add(day * time.Second), Invitations: service.InvitationsAll}
	for _, o := range occurrences(t, svc, req).Items {
		got[o.Summary] = o.Invitation.Answer
	}
	return got
}

// busyAt is the starts of the busy time of the rig's days, as hours of aliasDay.
func busyAt(t *testing.T, svc service.Agenda) []int {
	t.Helper()
	fb, _, err := svc.FreeBusy(t.Context(), service.OccurrencesRequest{From: aliasDay.Add(-day * time.Second), To: aliasDay.Add(day * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	out := []int{}
	for _, o := range fb {
		out = append(out, int(o.Start.Sub(aliasDay)/time.Hour))
	}
	slices.Sort(out)
	return out
}

// The invitations list gives the alias's answer, and an event the alias
// declined is free.
func TestAliasInvitationInAgenda(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mailAs(invite{uid: "dec@x", title: "Declined"}, "DECLINED")
		a.mailAs(invite{uid: "acc@x", title: "Accepted", start: aliasDay.Add(2 * time.Hour)}, "ACCEPTED")
		a.mailAs(invite{uid: "ten@x", title: "Tentative", start: aliasDay.Add(4 * time.Hour)}, "TENTATIVE")
		a.mail(invite{uid: "new@x", title: "Waiting", start: aliasDay.Add(6 * time.Hour)})
	})
	want := map[string]string{"Declined": "declined", "Accepted": "accepted", "Tentative": "tentative", "Waiting": "needs-action"}
	if got := answersOf(t, a.svc); !sameAnswers(got, want) {
		t.Errorf("answers %v, want %v", got, want)
	}
	if got := busyAt(t, a.svc); !slices.Equal(got, []int{2, 4, 6}) {
		t.Errorf("busy at hours %v, want [2 4 6]: the declined one is free", got)
	}
	// The event's own read judges as the list does.
	d, err := a.svc.Event(t.Context(), service.EventRef{CalendarID: a.cal, UID: "dec@x"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Invitation == nil || d.Invitation.Answer != "declined" || !d.ExternalOrganizer || !d.Own(aliasAddr) {
		t.Errorf("Event: invitation %+v, external organizer %v, alias own %v; want declined, external, own", d.Invitation, d.ExternalOrganizer, d.Own(aliasAddr))
	}
	// Unanswered: only the one waiting.
	req := service.OccurrencesRequest{From: aliasDay.Add(-day * time.Second), To: aliasDay.Add(day * time.Second), Invitations: service.InvitationsUnanswered}
	if items := occurrences(t, a.svc, req).Items; len(items) != 1 || items[0].Summary != "Waiting" {
		t.Errorf("unanswered: %d items, want the one waiting", len(items))
	}
}

func sameAnswers(a, b map[string]string) bool {
	return len(a) == len(b) && func() bool {
		for k, v := range a {
			if b[k] != v {
				return false
			}
		}
		return true
	}()
}

// Another event that invites the same alias, with no record, is not the
// person's: its answer is not read and it stays busy.
func TestAliasOwnForItsEventOnly(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.mailAs(invite{uid: "mine@x", title: "Mine"}, "DECLINED")
		start := aliasDay.Add(2 * time.Hour).Unix()
		a.f.AddEvent(a.cal, protontest.Event{UID: "other@x", Start: start, End: start + 3600,
			Card: card("other@x", "Other", start, "ORGANIZER;CN=Them:mailto:"+aliasOrganizer, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+aliasOrganizer,
				"ATTENDEE;PARTSTAT=DECLINED:mailto:"+aliasAddr)})
	})
	want := map[string]string{"Mine": "declined", "Other": "needs-action"}
	if got := answersOf(t, a.svc); !sameAnswers(got, want) {
		t.Errorf("answers %v, want %v", got, want)
	}
	if got := busyAt(t, a.svc); !slices.Equal(got, []int{2}) {
		t.Errorf("busy at hours %v, want [2]: the other event is not the alias's", got)
	}
	d, err := a.svc.Event(t.Context(), service.EventRef{CalendarID: a.cal, UID: "other@x"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Own(aliasAddr) {
		t.Error("the alias is the person's on an event with no record")
	}
}

// The record stays the person's when the switch is off: the agenda keeps its
// answer.
func TestAliasOwnWhateverTheSwitchSays(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mailAs(invite{title: "Kickoff"}, "DECLINED") })
	a.setSwitch(t, false)
	if got := answersOf(t, a.svc); got["Kickoff"] != "declined" {
		t.Errorf("answers %v, want Kickoff declined with the switch off", got)
	}
}

// The principal lists the aliases of the live records while the switch is on.
func TestAliasInAddressSet(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	addrs := func() []string {
		got, err := a.svc.Addresses(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	propfind := func() string {
		ask := `<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-user-address-set/></D:prop></D:propfind>`
		rec := a.do(t.Context(), "PROPFIND", service.AccountPath(answerID)+"principals/me/", []byte(ask), "Depth", "0")
		if rec.Code != http.StatusMultiStatus {
			t.Fatalf("PROPFIND = %d", rec.Code)
		}
		return rec.Body.String()
	}
	if got := addrs(); !slices.Contains(got, aliasAddr) || got[0] != "pcbfake@proton.local" {
		t.Errorf("Addresses %v, want the account's first, then the alias", got)
	}
	if body := propfind(); !strings.Contains(body, "mailto:"+aliasAddr) {
		t.Errorf("calendar-user-address-set lacks the alias:\n%s", body)
	}
	a.setSwitch(t, false)
	if got := addrs(); slices.Contains(got, aliasAddr) {
		t.Errorf("Addresses %v, want no alias with the switch off", got)
	}
	if body := propfind(); strings.Contains(body, aliasAddr) {
		t.Errorf("calendar-user-address-set holds the alias with the switch off:\n%s", body)
	}
	a.setSwitch(t, true)
	if got := addrs(); !slices.Contains(got, aliasAddr) {
		t.Errorf("Addresses %v, want the alias with the switch on again", got)
	}
	// A deleted record's alias leaves it.
	a.dropEvent(t) // the person deletes it: the next email finds it so
	a.mail(invite{title: "Kickoff again", seq: 1})
	a.pass(t, 2*time.Minute)
	if !a.event(t, aliasUID).Deleted {
		t.Fatal("the record does not say that the person deleted the event: the test does not exercise it")
	}
	if got := addrs(); slices.Contains(got, aliasAddr) {
		t.Errorf("Addresses %v, want no alias of a deleted record", got)
	}
}

// The copy in memory follows an update: an event added after the first read
// is the person's at once.
func TestAliasCopyFollowsUpdates(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, nil)
	if got := answersOf(t, a.svc); len(got) != 0 {
		t.Fatalf("answers %v before any email", got)
	}
	a.mailAs(invite{title: "Kickoff"}, "DECLINED")
	a.pass(t, 2*time.Minute)
	if got := answersOf(t, a.svc); got["Kickoff"] != "declined" {
		t.Errorf("answers %v, want Kickoff declined after the update", got)
	}
	if got := busyAt(t, a.svc); len(got) != 0 {
		t.Errorf("busy at hours %v, want the declined event free", got)
	}
}

// A record read on first use, by a command with no Serve, then forgotten at
// logout: a new login does not see the old aliases.
func TestAliasLogoutForgetsRecords(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, func(f *protontest.Fake, cal string) {
		start := aliasDay.Unix()
		f.AddEvent(cal, protontest.Event{UID: aliasUID, Start: start, End: start + 3600,
			Card: card(aliasUID, "Kickoff", start, "ORGANIZER;CN=Them:mailto:"+aliasOrganizer, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+aliasOrganizer,
				"ATTENDEE;PARTSTAT=DECLINED:mailto:"+aliasAddr)})
	})
	r.signIn(t)
	r.sync(t, false)
	err := r.aliases().Update(t.Context(), func(l *store.AliasLog) error {
		l.Events = []store.AliasEvent{{UID: aliasUID, Alias: aliasAddr, CalendarID: r.cal}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := answersOf(t, r.svc); got["Kickoff"] != "declined" {
		t.Fatalf("answers %v, want Kickoff declined by the record read on first use", got)
	}
	if _, err := r.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.aliases().Path); err == nil {
		t.Error("aliases.sealed remains")
	}
	r.clk.advance(2 * time.Minute) // the login guard
	r.signIn(t)
	r.sync(t, false)
	if got := answersOf(t, r.svc); got["Kickoff"] != "needs-action" {
		t.Errorf("answers %v after a new login, want the old record forgotten", got)
	}
}

// A logout while the records are being read for the first time: what was read
// is the old login's, and does not come back.
func TestAliasLogoutDuringTheFirstRead(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, nil)
	r.signIn(t)
	err := r.aliases().Update(t.Context(), func(l *store.AliasLog) error {
		l.Events = []store.AliasEvent{{UID: aliasUID, Alias: aliasAddr, CalendarID: r.cal}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	r.svc.SetWriteFault(func(stage string) error {
		if stage == "aliases-read" && reads.Add(1) == 1 {
			if _, err := r.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	for range 2 { // the first read, and what it left
		if r.svc.HasAlias(aliasUID) {
			t.Error("the record of before the logout is known after it")
		}
	}
	if n := reads.Load(); n != 2 {
		t.Errorf("the log was read %d times, want again after the logout, and kept", n)
	}
}

// A log that cannot be opened counts as no alias: the calendar still reads,
// one line says why and names nothing, and the log is tried again later.
func TestAliasLogUnreadableCountsAsNoAlias(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mailAs(invite{title: "Kickoff"}, "DECLINED") })
	path := a.aliases().Path
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a sealed log"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.stop(t)
	a.restart(t) // a new service: its copy is not loaded
	const line = "the alias log cannot be opened"
	before := strings.Count(a.logs.String(), line)
	for range 3 {
		if got := answersOf(t, a.svc); got["Kickoff"] != "needs-action" {
			t.Fatalf("answers %v, want Kickoff as no alias's with the log unreadable", got)
		}
	}
	logs := a.logs.String()
	if n := strings.Count(logs, line) - before; n != 1 {
		t.Errorf("%d lines about the log, want one", n)
	}
	for _, secret := range []string{aliasAddr, aliasOrganizer, aliasReverse, "Kickoff"} {
		for _, l := range strings.Split(logs, "\n") {
			if strings.Contains(l, line) && strings.Contains(l, secret) {
				t.Errorf("the line holds %q: %s", secret, l)
			}
		}
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	a.clk.advance(2 * time.Minute)
	if got := answersOf(t, a.svc); got["Kickoff"] != "declined" {
		t.Errorf("answers %v, want the log tried again", got)
	}
}

// A PUT of the event as it was served keeps its organizer and guests.
func TestAliasEventWrittenOverCalDAVKeepsItsGuests(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	url := caldavURL("", answerID, a.cal, service.ObjectName(aliasUID))
	got := a.do(t.Context(), http.MethodGet, url, nil)
	if got.Code != http.StatusOK {
		t.Fatalf("GET = %d", got.Code)
	}
	body := got.Body.String()
	put := a.do(t.Context(), http.MethodPut, url, []byte(body), "If-Match", got.Header().Get("ETag"))
	if put.Code/100 != 2 {
		t.Fatalf("PUT = %d: %s", put.Code, put.Body)
	}
	after := a.dav(t, a.cal, aliasUID)
	for _, l := range []string{"mailto:" + aliasOrganizer, "mailto:" + aliasAddr, "ORGANIZER;CN=Organizer:mailto:" + aliasOrganizer} {
		if !strings.Contains(after, l) {
			t.Errorf("after the write the event lacks %q:\n%s", l, after)
		}
	}
}
