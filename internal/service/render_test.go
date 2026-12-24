package service_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

func (e *env) changes(t *testing.T, cal, token string) service.ChangeSet {
	t.Helper()
	cs, err := e.svc.Changes(t.Context(), cal, token)
	if err != nil {
		t.Fatalf("Changes(%q): %v", token, err)
	}
	return cs
}

func changedUIDs(cs service.ChangeSet) []string {
	var out []string
	for _, c := range cs.Changed {
		out = append(out, c.UID)
	}
	return out
}

func deletedUIDs(cs service.ChangeSet) []string {
	var out []string
	for _, c := range cs.Deleted {
		out = append(out, c.UID)
	}
	return out
}

func (e *env) collection(t *testing.T, id string) service.Collection {
	t.Helper()
	list, err := e.svc.Collections(t.Context())
	if err != nil {
		t.Fatalf("Collections: %v", err)
	}
	for _, c := range list {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no collection %s in %+v", id, list)
	return service.Collection{}
}

// TestObjectChanges edits one rig step by step: each subtest builds on the
// state the previous one left.
func TestObjectChanges(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	work := e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	e.f.AddEvent(work, protontest.Event{UID: "a@x", Start: base, End: base + 3600, Notifications: []protontest.Notification{}})
	rid := base + day
	e.f.AddEvent(work, protontest.Event{UID: "s@x", Start: base, End: base + 3600, RRule: "FREQ=DAILY",
		Card: card("s@x", "Standup", base, "RRULE:FREQ=DAILY")})
	exc := e.f.AddEvent(work, protontest.Event{UID: "s@x", Start: rid, End: rid + 3600, RecurrenceID: &rid,
		Card: card("s@x", "Standup moved", rid, "RECURRENCE-ID:"+stamp(rid))})
	oldDup := e.f.AddEvent(work, protontest.Event{UID: "d@x", Start: base, End: base + 60, Card: card("d@x", "Old", base)})
	e.f.AddEvent(work, protontest.Event{UID: "d@x", Start: base, End: base + 60, Card: card("d@x", "New", base)})
	e.f.AddEvent(work, protontest.Event{UID: "e@x", Start: base, End: base + 60, Card: card("e@x", "E1", base)})
	e.f.AddEvent(work, protontest.Event{UID: "e@x", Start: base, End: base + 60, Card: card("e@x", "E2", base)})
	e.f.AddEvent(work, protontest.Event{UID: "f@x", Start: base, End: base + 60, Card: card("f@x", "F1", base)})
	e.f.AddEvent(work, protontest.Event{UID: "f@x", Start: base, End: base + 60, Card: card("f@x", "F2", base)})
	// Other's first listed key opens with no passphrase (until reactivated).
	other := e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Other", ExtraLockedKey: true})
	e.f.AddEvent(other, protontest.Event{UID: "o1@x", Start: base, End: base + 60})
	e.signIn(t)
	e.sync(t, false)
	etags0, tok0 := e.listing(t, work)
	top := t // a service opened in a subtest lives for the whole test

	var tok1 string
	t.Run("TestObjectETagChangesWithAnyRow", func(t *testing.T) {
		e.f.UpdateEvent(work, exc, protontest.Event{UID: "s@x", Start: rid, End: rid + 3600, RecurrenceID: &rid,
			Card: card("s@x", "Standup cancelled", rid, "RECURRENCE-ID:"+stamp(rid))})
		e.sync(t, false)
		etags, tok := e.listing(t, work)
		if etags["s@x"] == etags0["s@x"] || etags["a@x"] != etags0["a@x"] || tok == tok0 {
			t.Errorf("after an exception edit: ETags %v (were %v), token %q (was %q); want only s@x's ETag and the token changed", etags, etags0, tok, tok0)
		}
		o := e.objects(t, work, "s@x")["s@x"]
		contains(t, "s@x", o.Data, "SUMMARY:Standup\r\n", "SUMMARY:Standup cancelled\r\n")
		if o.ETag != etags["s@x"] {
			t.Errorf("object ETag %q, listing %q", o.ETag, etags["s@x"])
		}
		cs := e.changes(t, work, tok0)
		if !slices.Equal(changedUIDs(cs), []string{"s@x"}) || len(cs.Deleted) != 0 || cs.Token != tok || cs.Changed[0].ETag != etags["s@x"] {
			t.Errorf("Changes(before the edit) = %+v, want s@x changed and token %q", cs, tok)
		}
		tok1 = tok
	})

	// Ruling M3-R11: the calendar ID is in the token's generation, so a
	// token of another calendar never reads as a delta.
	t.Run("TokenOfAnotherCalendarListsInFull", func(t *testing.T) {
		e.f.AddEvent(other, protontest.Event{UID: "o2@x", Start: base, End: base + 60})
		e.sync(t, false) // other now stands past work's token, o1@x below it
		cs := e.changes(t, other, tok1)
		if !slices.Equal(changedUIDs(cs), []string{"o1@x", "o2@x"}) {
			t.Errorf("Changes(other, work's token) = %+v, want every object of other", cs)
		}
	})

	// Ruling M3-R12: a calendar dropped and created again under its ID
	// refuses the tokens of its former life (whose deletions it lost).
	t.Run("RecreatedCalendarRefusesOldTokens", func(t *testing.T) {
		_, tokO := e.listing(t, other)
		db, err := cache.Open(cache.Path(e.dirs.State), e.f.UserID(e.f.Username))
		if err != nil {
			t.Fatal(err)
		}
		err = db.DropCalendar(t.Context(), other)
		_ = db.Close()
		if err != nil {
			t.Fatal(err)
		}
		e.sync(t, false) // other is listed again and created anew
		_, err = e.svc.Changes(t.Context(), other, tokO)
		if !errors.Is(err, service.ErrInvalidSyncToken) {
			t.Errorf("Changes(token of the former calendar) = %v, want ErrInvalidSyncToken", err)
		}
		_, tok := e.listing(t, other)
		if cs := e.changes(t, other, tok); len(cs.Changed)+len(cs.Deleted) != 0 {
			t.Errorf("Changes(token of the new calendar) = %+v, want nothing", cs)
		}
	})

	t.Run("TestChangesSinceToken", func(t *testing.T) {
		// Deleting an exception changes its UID's object; it is no deletion.
		e.f.DeleteEvent(work, exc)
		e.sync(t, false)
		cs := e.changes(t, work, tok1)
		if !slices.Equal(changedUIDs(cs), []string{"s@x"}) || len(cs.Deleted) != 0 {
			t.Errorf("after deleting the exception: %+v, want s@x changed, nothing deleted", cs)
		}
		lacks(t, "s@x", e.objects(t, work, "s@x")["s@x"].Data, "Standup cancelled")
		tok2 := cs.Token
		// Deleting the last row of a UID is a deletion, reported once.
		var a string
		for _, ev := range e.events(t, service.EventsRequest{Calendar: work}) {
			if ev.UID == "a@x" {
				a = ev.ID
			}
		}
		e.f.DeleteEvent(work, a)
		e.f.AddEvent(work, protontest.Event{UID: "n@x", Start: base, End: base + 60})
		e.sync(t, false)
		cs = e.changes(t, work, tok2)
		if !slices.Equal(changedUIDs(cs), []string{"n@x"}) || !slices.Equal(deletedUIDs(cs), []string{"a@x"}) {
			t.Errorf("after deleting a@x and adding n@x: %+v", cs)
		}
		if again := e.changes(t, work, cs.Token); len(again.Changed)+len(again.Deleted) != 0 || again.Token != cs.Token {
			t.Errorf("Changes(latest token) = %+v, want nothing", again)
		}
		// An older token (before any deletion) stays valid and sees it all.
		old := e.changes(t, work, tok1)
		if !slices.Equal(changedUIDs(old), []string{"n@x", "s@x"}) || !slices.Equal(deletedUIDs(old), []string{"a@x"}) || old.Token != cs.Token {
			t.Errorf("Changes(older token) = %+v", old)
		}
		if got := e.objects(t, work, "a@x")["a@x"]; !got.Missing {
			t.Errorf("deleted a@x = %+v, want Missing", got)
		}
		// A deletion recorded without its UID (early M2 files) cannot be
		// named: a token from before it is refused, a later one is not.
		raw, err := sql.Open("sqlite", cache.Path(e.dirs.State))
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.ExecContext(t.Context(), `UPDATE tombstones SET uid = ''`)
		_ = raw.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Changes(t.Context(), work, tok1); !errors.Is(err, service.ErrInvalidSyncToken) {
			t.Errorf("Changes(token before an unnamed deletion) = %v, want ErrInvalidSyncToken", err)
		}
		if _, err := e.svc.Changes(t.Context(), work, cs.Token); err != nil {
			t.Errorf("Changes(token after the unnamed deletion) = %v", err)
		}
	})

	t.Run("TestObjectETagChangesWithDefaultNotifications", func(t *testing.T) {
		before, beforeTok := e.listing(t, work)
		beforeCTag := e.collection(t, work).CTag
		e.f.SetDefaultNotifications(work, []protontest.Notification{{Type: 1, Trigger: "-PT30M"}}, nil)
		// The settings are read with the keys, once per process: a new one.
		e.svc = e.open(top)
		after, _ := e.listing(t, work)
		afterCTag := e.collection(t, work).CTag
		if after["s@x"] == before["s@x"] || afterCTag == beforeCTag {
			t.Errorf("same rows, new default notifications: ETag %q -> %q, CTag %q -> %q; want both changed", before["s@x"], after["s@x"], beforeCTag, afterCTag)
		}
		contains(t, "s@x", e.objects(t, work, "s@x")["s@x"].Data, "TRIGGER:-PT30M\r\n")
		if cs := e.changes(t, work, beforeTok); len(cs.Changed) != len(after) {
			t.Errorf("Changes(token before the change) = %+v, want all %d objects", cs, len(after))
		}
	})

	t.Run("KeyRotationChangesETagsAndGeneration", func(t *testing.T) {
		before, beforeTok := e.listing(t, work)
		e.f.RotateCalendarKey(work)
		e.svc = e.open(top) // a restart reads the bootstrap again
		after, tok := e.listing(t, work)
		if after["s@x"] == before["s@x"] || tok == beforeTok {
			t.Errorf("after a key rotation: ETag %q -> %q, token %q -> %q; want both changed", before["s@x"], after["s@x"], beforeTok, tok)
		}
		if cs := e.changes(t, work, beforeTok); len(cs.Changed) != len(after) {
			t.Errorf("Changes(token before the rotation) = %+v, want all %d objects", cs, len(after))
		}
		contains(t, "s@x", e.objects(t, work, "s@x")["s@x"].Data, "SUMMARY:Standup\r\n")
	})

	// Ruling M3-R16: a key that opens now under the same ID (reactivation)
	// changes the render inputs.
	t.Run("KeyReactivationChangesETagsAndGeneration", func(t *testing.T) {
		before, beforeTok := e.listing(t, other)
		e.f.ReactivateCalendarKey(other)
		e.svc = e.open(top) // a restart reads the bootstrap again
		after, tok := e.listing(t, other)
		if after["o1@x"] == before["o1@x"] || tok == beforeTok {
			t.Errorf("after a key reactivation: ETag %q -> %q, token %q -> %q; want both changed", before["o1@x"], after["o1@x"], beforeTok, tok)
		}
	})

	t.Run("DuplicateCountFollowsTheRows", func(t *testing.T) {
		contains(t, "d@x", e.objects(t, work, "d@x")["d@x"].Data, "SUMMARY:New\r\n")
		e.objects(t, work, "e@x", "f@x")
		if n := e.svc.RenderCounts().DuplicateMasters; n != 3 {
			t.Errorf("DuplicateMasters = %d, want 3 (d@x, e@x, f@x)", n)
		}
		e.f.DeleteEvent(work, oldDup)
		e.sync(t, false)
		e.objects(t, work, "d@x")
		if n := e.svc.RenderCounts().DuplicateMasters; n != 2 {
			t.Errorf("DuplicateMasters after d@x's duplicate is gone = %d, want 2", n)
		}
		// A UID deleted whole stops counting once a read sees it gone: a
		// listing, or a delta (sync-collection).
		deleteUID := func(uid string) {
			t.Helper()
			for _, ev := range e.events(t, service.EventsRequest{Calendar: work}) {
				if ev.UID == uid {
					e.f.DeleteEvent(work, ev.ID)
				}
			}
			e.sync(t, false)
		}
		deleteUID("e@x")
		_, tok := e.listing(t, work)
		if n := e.svc.RenderCounts().DuplicateMasters; n != 1 {
			t.Errorf("DuplicateMasters after a listing without e@x = %d, want 1 (f@x)", n)
		}
		deleteUID("f@x")
		if cs := e.changes(t, work, tok); !slices.Equal(deletedUIDs(cs), []string{"f@x"}) {
			t.Fatalf("Changes = %+v, want f@x deleted", cs)
		}
		if n := e.svc.RenderCounts().DuplicateMasters; n != 0 {
			t.Errorf("DuplicateMasters after a delta named f@x deleted = %d, want 0", n)
		}
	})

	t.Run("TestKeysDroppedOnLogout", func(t *testing.T) {
		e.objects(t, work, "s@x") // keys and the rendered object are held
		if !e.svc.HasKeys() {
			t.Fatal("no keys held after a read")
		}
		// Reads running while the logout drops the keys (go test -race): they
		// answer or fail, never use cleared keys.
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 5 {
					_, _ = e.svc.ObjectsByUID(t.Context(), work, []string{"s@x", "d@x"})
				}
			})
		}
		if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if e.svc.HasKeys() {
			t.Error("keys held after logout")
		}
		_, err := e.svc.ObjectsByUID(t.Context(), work, []string{"s@x"})
		_ = wantExit(t, err, exitcode.MustAct)
		e.clk.advance(61 * time.Second) // the login guard
		e.signIn(t)
		e.sync(t, false)
		boots, decrypts := e.f.Calls("GET", "/calendar/v2/"+work+"/bootstrap"), e.svc.Decrypts()
		contains(t, "s@x", e.objects(t, work, "s@x")["s@x"].Data, "SUMMARY:Standup\r\n")
		if n := e.f.Calls("GET", "/calendar/v2/"+work+"/bootstrap") - boots; n != 1 {
			t.Errorf("the read after a new login fetched the bootstrap %d times, want 1", n)
		}
		if e.svc.Decrypts() == decrypts {
			t.Error("the read after a new login decrypted nothing: the rendered objects outlived the logout")
		}
	})

	t.Run("ALoadStartedDuringLogoutInstallsNoKeys", func(t *testing.T) {
		// A read that starts after the logout dropped the keys and before it
		// wiped the stored session finds the session still stored: it must
		// not leave unlocked keys behind once Logout returns.
		var during error
		e.svc.OnWipe(func() {
			_, during = e.svc.ObjectsByUID(t.Context(), work, []string{"s@x"})
		})
		if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
			t.Fatal(err)
		}
		e.svc.OnWipe(nil)
		if e.svc.HasKeys() {
			t.Error("keys held after a logout that a read started inside")
		}
		if during == nil {
			t.Error("a read started during the logout was answered")
		}
		if e.svc.HasCachedClient() {
			t.Error("a client of the wiped session is cached after logout")
		}
		e.clk.advance(61 * time.Second) // the login guard
		e.signIn(t)
		e.sync(t, false)
	})

	t.Run("ALoadThatReadTheSessionBeforeALogoutInstallsNoKeys", func(t *testing.T) {
		// The load read the stored session, then the whole logout ran (the
		// revoke failed, so the session is still live at Proton), then the
		// load went on with its stale client: its Proton calls succeed, and
		// it must still install nothing.
		e.f.FailNext("DELETE", "/auth/v4", 400, 2001, 0)
		var inner error
		e.svc.BeforeKeyLoad(func() {
			e.svc.BeforeKeyLoad(nil)
			if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
				inner = err
			}
		})
		_, err := e.svc.ObjectsByUID(t.Context(), work, []string{"s@x"})
		if inner != nil {
			t.Fatal(inner)
		}
		if e.svc.HasKeys() {
			t.Error("keys held after a logout that ran inside a load")
		}
		if err == nil {
			t.Error("a load that straddled a logout was answered")
		}
		e.clk.advance(61 * time.Second) // the login guard
		e.signIn(t)
		e.sync(t, false)
	})

	t.Run("ALoadThatReloggedInThenSawALogoutInstallsNoKeys", func(t *testing.T) {
		// The session ended, the load relogged in (relogin returned, mu
		// released), a whole logout ran with a failed revoke, and the load
		// went on with the relogin's client: it must install nothing.
		if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
			t.Fatal(err)
		}
		e.clk.advance(61 * time.Second) // the login guard
		e.loginUnattended(t, false)
		e.sync(t, false)
		e.f.RevokeSessions()
		e.clk.advance(61 * time.Second)
		e.f.FailNext("DELETE", "/auth/v4", 400, 2001, 0)
		var inner error
		e.svc.AfterRelogin(func() {
			e.svc.AfterRelogin(nil)
			if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
				inner = err
			}
		})
		_, err := e.svc.ObjectsByUID(t.Context(), work, []string{"s@x"})
		if inner != nil {
			t.Fatal(inner)
		}
		if e.svc.HasKeys() {
			t.Error("keys held after a logout that ran between a relogin and its retry")
		}
		if err == nil {
			t.Error("a load that straddled a logout was answered")
		}
		e.clk.advance(61 * time.Second)
		e.signIn(t)
		e.sync(t, false)
	})

	t.Run("CloseDropsKeysAndALoadRacingItInstallsNothing", func(t *testing.T) {
		gate := &bootstrapGate{entered: make(chan struct{}), release: make(chan struct{})}
		svc, err := service.NewLocal(service.Options{Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep,
			HTTP: &http.Client{Transport: gate}})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := svc.ObjectsByUID(t.Context(), work, []string{"s@x"})
			done <- err
		}()
		<-gate.entered // the load is fetching the bootstrap
		if err := svc.Close(); err != nil {
			t.Fatal(err)
		}
		close(gate.release)
		_ = wantExit(t, <-done, exitcode.Blocked)
		if svc.HasKeys() {
			t.Error("a load that raced Close installed its keys")
		}
		// Close completing before a load reads the generation: the load
		// must still install nothing.
		late, err := service.NewLocal(service.Options{Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep})
		if err != nil {
			t.Fatal(err)
		}
		late.BeforeKeyLoad(func() { _ = late.Close() })
		_, err = late.ObjectsByUID(t.Context(), work, []string{"s@x"})
		_ = wantExit(t, err, exitcode.Blocked)
		if late.HasKeys() {
			t.Error("a load starting after Close installed its keys")
		}
		e.objects(t, work, "s@x")
		if err := e.svc.Close(); err != nil {
			t.Fatal(err)
		}
		if e.svc.HasKeys() {
			t.Error("keys held after Close")
		}
	})
}

// bootstrapGate holds the first calendar bootstrap request until release.
type bootstrapGate struct {
	once             sync.Once
	entered, release chan struct{}
}

func (g *bootstrapGate) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/bootstrap") {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return http.DefaultTransport.RoundTrip(r)
}

// answersRig is a synced account holding an event it organises, an
// invitation and a personal event, the answers switch off.
func answersRig(t *testing.T) (e *env, cal string) {
	t.Helper()
	e = newEnv(t, protontest.Options{})
	cal = e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	e.f.AddEvent(cal, protontest.Event{UID: "org@x", Start: base, End: base + 3600, Notifications: []protontest.Notification{},
		Card: card("org@x", "Planning", base, "ORGANIZER;CN=Me:mailto:pcbfake@proton.local",
			"ATTENDEE;CN=Ann;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=tokann:mailto:ann@example.org",
			"ATTENDEE;CN=Bob;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=tokbob:mailto:bob@example.org")})
	e.f.AddEvent(cal, protontest.Event{UID: "inv@x", Start: base, End: base + 3600, Author: "boss@example.org", Notifications: []protontest.Notification{},
		Card: card("inv@x", "Board", base, "ORGANIZER;CN=Boss:mailto:boss@example.org",
			"ATTENDEE;CN=Me;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=tokme:mailto:pcbfake@proton.local")})
	e.f.AddEvent(cal, protontest.Event{UID: "own@x", Start: base, End: base + 3600, Notifications: []protontest.Notification{},
		Card: card("own@x", "Lunch", base)})
	e.signIn(t)
	e.sync(t, false)
	return e, cal
}

func setAnswers(t *testing.T, e *env, on bool) {
	t.Helper()
	if err := store.UpdateState(e.dirs.State, func(s *store.State) error { s.Answers = on; return nil }); err != nil {
		t.Fatal(err)
	}
}

// While the answers switch is on, the attendees of an event the account
// organises carry SCHEDULE-AGENT=CLIENT, once each; an invitation's and a
// personal event's do not. Off, none does.
func TestScheduleAgentClientOnOrganisedEvents(t *testing.T) {
	t.Parallel()
	e, cal := answersRig(t)
	const param = "SCHEDULE-AGENT=CLIENT"
	count := func(uid string) (n, attendees int) {
		d := e.objects(t, cal, uid)[uid].Data
		for _, l := range strings.Split(string(d), "\r\n") {
			if strings.HasPrefix(l, "ATTENDEE") {
				attendees++
				n += strings.Count(l, param)
			}
		}
		return
	}
	for _, on := range []bool{false, true, false} {
		setAnswers(t, e, on)
		for uid, want := range map[string]struct{ params, attendees int }{
			"org@x": {map[bool]int{true: 2}[on], 2}, "inv@x": {0, 1}, "own@x": {0, 0},
		} {
			if n, a := count(uid); n != want.params || a != want.attendees {
				t.Errorf("switch %v: %s has %d %s on %d ATTENDEE lines, want %d on %d", on, uid, n, param, a, want.params, want.attendees)
			}
		}
	}
}

// A flip of the switch changes every object's ETag, the collection's CTag
// and the sync-token generation at once, so clients fetch everything again.
func TestAnswersToggleChangesETagAndToken(t *testing.T) {
	t.Parallel()
	e, cal := answersRig(t)
	etags0, tok0 := e.listing(t, cal)
	ctag0 := e.collection(t, cal).CTag
	setAnswers(t, e, true)
	etags1, tok1 := e.listing(t, cal)
	for uid, old := range etags0 {
		if etags1[uid] == old || etags1[uid] == "" {
			t.Errorf("%s: ETag %q after the flip, was %q", uid, etags1[uid], old)
		}
	}
	if tok1 == tok0 {
		t.Errorf("token %q after the flip, unchanged", tok1)
	}
	if ctag := e.collection(t, cal).CTag; ctag == ctag0 {
		t.Errorf("CTag %q after the flip, unchanged", ctag)
	}
	// Ruling M3-R11: a token of another generation lists every object as
	// changed (not an error), under the new token.
	cs := e.changes(t, cal, tok0)
	if got := changedUIDs(cs); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"inv@x", "org@x", "own@x"}) || cs.Token != tok1 {
		t.Errorf("Changes(token of before the flip) = %+v, want every object changed under %q", cs, tok1)
	}
	if cs := e.changes(t, cal, tok1); len(cs.Changed)+len(cs.Deleted) != 0 {
		t.Errorf("Changes(token of after the flip) = %+v, want nothing", cs)
	}
	setAnswers(t, e, false)
	etags2, _ := e.listing(t, cal)
	if etags2["org@x"] != etags0["org@x"] {
		t.Errorf("flipped back: ETag %q, want the original %q", etags2["org@x"], etags0["org@x"])
	}
}

func setInvites(t *testing.T, e *env, answers, invites bool) {
	t.Helper()
	if err := store.UpdateState(e.dirs.State, func(s *store.State) error { s.Answers, s.Invites = answers, invites; return nil }); err != nil {
		t.Fatal(err)
	}
}

// organisedServed is org@x of answersRig as served with answers on before the
// invites switch existed, byte for byte.
const organisedServed = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//pcb//proton-calendar-bridge//EN\r\nCALSCALE:GREGORIAN\r\n" +
	"BEGIN:VEVENT\r\nUID:org@x\r\nDTSTAMP:20270115T080000Z\r\nDTSTART:20270115T080000Z\r\nDTEND:20270115T090000Z\r\n" +
	"ORGANIZER;CN=Me:mailto:pcbfake@proton.local\r\nSUMMARY:Planning\r\n" +
	"ATTENDEE;CN=Ann;PARTSTAT=NEEDS-ACTION;SCHEDULE-AGENT=CLIENT:mailto:ann@exam\r\n ple.org\r\n" +
	"ATTENDEE;CN=Bob;PARTSTAT=NEEDS-ACTION;SCHEDULE-AGENT=CLIENT:mailto:bob@exam\r\n ple.org\r\n" +
	"END:VEVENT\r\nEND:VCALENDAR\r\n"

// served is all a client may compare of calendar cal on one family of URLs
// (ctx), read as its requests do; the ways to read an ETag or a token must
// agree. org is org@x's body.
type served struct {
	etags            map[string]string
	token, ctag, org string
}

func (e *env) served(t *testing.T, ctx context.Context, cal string) served {
	t.Helper()
	infos, token, err := e.svc.Objects(ctx, cal)
	if err != nil {
		t.Fatal(err)
	}
	out := served{etags: map[string]string{}, token: token}
	for _, o := range infos {
		out.etags[o.UID] = o.ETag
		objs, err := e.svc.ObjectsByUID(ctx, cal, []string{o.UID})
		if err != nil || len(objs) != 1 || objs[0].ETag != o.ETag {
			t.Errorf("%s: ObjectsByUID = %+v, %v; want the listing's ETag %s", o.UID, objs, err, o.ETag)
			continue
		}
		if o.UID == "org@x" {
			out.org = string(objs[0].Data)
		}
	}
	all, err := e.svc.Changes(ctx, cal, "")
	if err != nil || all.Token != token || len(all.Changed) != len(infos) {
		t.Errorf("Changes = %+v, %v; want the listing's objects and token %s", all, err, token)
	}
	for _, o := range all.Changed {
		if o.ETag != out.etags[o.UID] {
			t.Errorf("%s: Changes gives ETag %s, the listing %s", o.UID, o.ETag, out.etags[o.UID])
		}
	}
	colls, err := e.svc.Collections(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range colls {
		if c.ID == cal {
			out.ctag = c.CTag
			if c.SyncToken != token {
				t.Errorf("the collection's token %s, the listing's %s", c.SyncToken, token)
			}
		}
	}
	return out
}

func (s served) equal(o served) bool {
	return maps.Equal(s.etags, o.etags) && s.token == o.token && s.ctag == o.ctag && s.org == o.org
}

// With the invites switch off nothing of what pcb served before it changes,
// on either family of URLs; and invites alone in state.json, without answers,
// is off.
func TestInvitesOffIsUnchanged(t *testing.T) {
	t.Parallel()
	e, cal := answersRig(t)
	account := service.WithAccountURL(t.Context())
	off := e.served(t, t.Context(), cal)
	setInvites(t, e, false, true)
	if got := e.served(t, account, cal); !got.equal(off) {
		t.Errorf("invites without answers: served %+v, want as with both off %+v", got, off)
	}
	setInvites(t, e, true, false)
	compat, own := e.served(t, t.Context(), cal), e.served(t, account, cal)
	if compat.org != organisedServed {
		t.Errorf("answers on, invites off: served\n%s\nwant\n%s", compat.org, organisedServed)
	}
	if !own.equal(compat) {
		t.Errorf("answers on, invites off: the account's own URLs serve %+v, the compatibility URLs %+v; want the same", own, compat)
	}
}

// While invites is on, the meetings the account organises are served on its
// own URLs without the forced SCHEDULE-AGENT=CLIENT, under other ETags, CTag
// and tokens; the compatibility URLs, where pcb never invites, serve what
// they did.
func TestInvitesViewOnTheAccountsOwnURLsOnly(t *testing.T) {
	t.Parallel()
	e, cal := answersRig(t)
	account := service.WithAccountURL(t.Context())
	setInvites(t, e, true, false)
	before := e.served(t, account, cal)
	setInvites(t, e, true, true)
	if got := e.served(t, t.Context(), cal); !got.equal(before) || got.org != organisedServed {
		t.Errorf("the compatibility URLs serve %+v, want as with invites off %+v", got, before)
	}
	own := e.served(t, account, cal)
	if want := strings.ReplaceAll(unfold(organisedServed), ";SCHEDULE-AGENT=CLIENT", ""); unfold(own.org) != want {
		t.Errorf("the account's own URLs serve\n%s\nwant\n%s", own.org, want)
	}
	for uid, old := range before.etags {
		if own.etags[uid] == old {
			t.Errorf("%s: the ETag did not change", uid)
		}
	}
	if own.token == before.token || own.ctag == before.ctag {
		t.Errorf("token %s, CTag %s: unchanged", own.token, own.ctag)
	}
	// A client that comes with a token of before reads everything again, once.
	cs, err := e.svc.Changes(account, cal, before.token)
	if err != nil || len(cs.Changed) != 3 || cs.Token != own.token {
		t.Errorf("Changes(token of before the flip) = %+v, %v; want the 3 objects under %s", cs, err, own.token)
	}
	if cs, err = e.svc.Changes(account, cal, own.token); err != nil || len(cs.Changed)+len(cs.Deleted) != 0 {
		t.Errorf("Changes(the new token) = %+v, %v; want nothing", cs, err)
	}
	setInvites(t, e, true, false)
	if got := e.served(t, account, cal); !got.equal(before) {
		t.Errorf("turned off again: served %+v, want %+v", got, before)
	}
}

func unfold(s string) string { return strings.ReplaceAll(s, "\r\n ", "") }

// In a calendar shared with the account pcb never invites, though it can
// write there: nothing changes with the switch. Permissions are read again
// while pcb serves, so a calendar that stops being the account's own follows.
func TestInvitesViewNotInASharedCalendar(t *testing.T) {
	t.Parallel()
	e, cal := answersRig(t)
	account := service.WithAccountURL(t.Context())
	setInvites(t, e, true, false)
	before := e.served(t, account, cal)
	setInvites(t, e, true, true)
	s := e.serve(t)
	s.next(t, true)
	if got := e.served(t, account, cal); strings.Contains(got.org, "SCHEDULE-AGENT") {
		t.Fatalf("precondition: the account's own calendar still serves\n%s", got.org)
	}
	e.f.SetPermissions(cal, 112) // Proton's edit share
	e.clk.advance(10*time.Minute + time.Second)
	s.next(t, false)
	if c := e.collection(t, cal); c.ReadOnly {
		t.Fatal("precondition: an edit share can be written")
	}
	if got := e.served(t, account, cal); !got.equal(before) || got.org != organisedServed {
		t.Errorf("a shared calendar serves %+v, want as with invites off %+v", got, before)
	}
	s.stop(t)
}

// Until pcb sends invitations, a save or a delete with the invites switch on
// that must tell guests, or adds one, is refused (503): nothing is sent and
// nothing written. The rest is saved, and with the switch off all is as
// before.
func TestAMeetingIsNotWrittenUntold(t *testing.T) {
	t.Parallel()
	meeting := card("org@x", "Planning", base, "ORGANIZER;CN=Me:mailto:"+answerMe,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=tokann:mailto:ann@example.org")
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddEvent(cal, protontest.Event{UID: "org@x", Start: base, End: base + 3600, Color: green, Card: meeting})
	})
	url := func(uid string) string { return caldavURL("", answerID, a.cal, service.ObjectName(uid)) }
	served := a.do(t.Context(), http.MethodGet, url("org@x"), nil).Body.Bytes()
	newMeeting := edit(t, newEvent("new@x", "Kick-off"), "SUMMARY:", "ORGANIZER:mailto:"+answerMe+"\r\nATTENDEE:mailto:bob@example.org\r\nSUMMARY:")
	requests := []struct {
		name, method, uid string
		body              []byte
		off               int // the answer with the switch off
	}{
		{"a new meeting", http.MethodPut, "new@x", newMeeting, http.StatusForbidden},
		{"a guest pcb does not email added", http.MethodPut, "org@x", edit(t, served, "SUMMARY:", "ATTENDEE;SCHEDULE-AGENT=CLIENT:mailto:bob@example.org\r\nSUMMARY:"), http.StatusForbidden},
		{"a title", http.MethodPut, "org@x", edit(t, served, "SUMMARY:Planning", "SUMMARY:Planning v2"), http.StatusNoContent},
		{"a delete", http.MethodDelete, "org@x", nil, http.StatusNoContent},
	}
	setInvites(t, a.env, true, true)
	before := raws(a.proton(t, "org@x"))
	for _, r := range requests {
		rec := a.do(t.Context(), r.method, url(r.uid), r.body)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "attendee-change") {
			t.Errorf("%s = %d %s, want 503 attendee-change", r.name, rec.Code, rec.Body)
		}
	}
	if sent, calls := a.f.SentMail(), a.sendCalls(); len(sent) != 0 || calls != 0 {
		t.Errorf("refused saves sent %d emails and made %d sync calls, want none", len(sent), calls)
	}
	if got := raws(a.proton(t, "org@x")); !slices.Equal(got, before) || len(a.proton(t, "new@x")) != 0 {
		t.Errorf("Proton's rows changed:\n%s\nwant\n%s", got, before)
	}
	if rec := a.do(t.Context(), http.MethodPut, url("own@x"), newEvent("own@x", "Alone")); rec.Code != http.StatusCreated {
		t.Errorf("an event without guests = %d %s, want 201", rec.Code, rec.Body)
	}
	if rec := a.do(t.Context(), http.MethodDelete, url("own@x"), nil); rec.Code != http.StatusNoContent {
		t.Errorf("its delete = %d %s, want 204", rec.Code, rec.Body)
	}
	setInvites(t, a.env, true, false)
	for _, r := range requests {
		if rec := a.do(t.Context(), r.method, url(r.uid), r.body); rec.Code != r.off {
			t.Errorf("the switch off: %s = %d %s, want %d", r.name, rec.Code, rec.Body, r.off)
		}
	}
}

// A calendar app that still holds a meeting served with SCHEDULE-AGENT=CLIENT
// when the switch goes on cannot save it (412): pcb would keep guests nobody
// emails. It reads it again, and saves and deletes under the ETag of the URLs
// it uses, never the other family's.
func TestInvitesSwitchChangesETagsOfOrganisedMeetings(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		for _, uid := range []string{"org@x", "org2@x"} {
			f.AddEvent(cal, protontest.Event{UID: uid, Start: base, End: base + 3600, Color: green,
				Card: card(uid, "Planning", base, "ORGANIZER;CN=Me:mailto:"+answerMe,
					"ATTENDEE;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=tokann:mailto:ann@example.org",
					"ATTENDEE;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=tokbob:mailto:bob@example.org")})
		}
	})
	own := func(uid string) string { return caldavURL("", answerID, a.cal, service.ObjectName(uid)) }
	compat := func(uid string) string { return strings.Replace(own(uid), "/dav/"+answerID+"/", "/dav/", 1) }
	read := func(url string, clients int) (body []byte, etag string) {
		t.Helper()
		rec := a.do(t.Context(), http.MethodGet, url, nil)
		body, etag = rec.Body.Bytes(), rec.Header().Get("ETag")
		if n := bytes.Count(body, []byte("SCHEDULE-AGENT=CLIENT")); rec.Code != http.StatusOK || etag == "" || n != clients {
			t.Fatalf("GET %s = %d, ETag %q, SCHEDULE-AGENT=CLIENT %d times, want %d:\n%s", url, rec.Code, etag, n, clients, body)
		}
		return body, etag
	}
	held, e1 := read(own("org@x"), 2)
	setInvites(t, a.env, true, true)
	fresh, e2 := read(own("org@x"), 0)
	if e2 == e1 {
		t.Fatal("the ETag did not change with the switch")
	}
	for _, req := range []struct {
		method, url, etag string
	}{
		{http.MethodPut, own("org@x"), e1}, {http.MethodDelete, own("org@x"), e1},
		{http.MethodPut, compat("org@x"), e2}, {http.MethodDelete, compat("org@x"), e2},
	} {
		var body []byte
		if req.method == http.MethodPut {
			body = edit(t, held, "SUMMARY:Planning", "SUMMARY:Moved")
		}
		if rec := a.do(t.Context(), req.method, req.url, body, "If-Match", req.etag); rec.Code != http.StatusPreconditionFailed {
			t.Errorf("%s %s under the other view's ETag = %d, want 412", req.method, req.url, rec.Code)
		}
	}
	if calls, sent := a.f.SyncCalls(), a.f.SentMail(); len(calls) != 0 || len(sent) != 0 {
		t.Errorf("refused saves made %d sync calls and sent %d emails, want none", len(calls), len(sent))
	}

	// A change no guest sees: one they must be told of is refused for now
	// (TestAMeetingIsNotWrittenUntold), as the delete below, past its ETag.
	rec := a.do(t.Context(), http.MethodPut, own("org@x"), edit(t, fresh, "SUMMARY:Planning", "TRANSP:TRANSPARENT\r\nSUMMARY:Planning"), "If-Match", e2)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("PUT under the current ETag = %d %s, want 204", rec.Code, rec.Body)
	}
	saved, e3 := read(own("org@x"), 0)
	contains(t, "the saved meeting", saved, "TRANSP:TRANSPARENT")
	if rec := a.do(t.Context(), http.MethodDelete, own("org@x"), nil, "If-Match", e3); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("DELETE under the current ETag = %d %s, want 503", rec.Code, rec.Body)
	}
	body, e4 := read(compat("org2@x"), 2)
	rec = a.do(t.Context(), http.MethodPut, compat("org2@x"), edit(t, body, "SUMMARY:Planning", "SUMMARY:Planning v2"), "If-Match", e4)
	if rec.Code != http.StatusNoContent {
		t.Errorf("PUT on the compatibility URL under its ETag = %d %s, want 204", rec.Code, rec.Body)
	}
}
