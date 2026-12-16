package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
	"github.com/Barben360/proton-calendar-bridge/internal/syncer"
)

func (e *env) health(t *testing.T) service.Health {
	t.Helper()
	h, err := e.svc.Health(t.Context())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	return h
}

func calHealth(t *testing.T, h service.Health, id string) service.CalendarHealth {
	t.Helper()
	for _, c := range h.Calendars {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no calendar %s in %+v", id, h.Calendars)
	return service.CalendarHealth{}
}

// Outside Serve there is no live state to report.
func TestHealthOutsideServeIsStopped(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	check := func(step string) {
		t.Helper()
		h := e.health(t)
		if h.Serve != service.ServeStopped || h.Since != nil || h.Calendars == nil || len(h.Calendars) != 0 || h.LastPass != nil || h.Idle {
			t.Errorf("%s: %+v, want stopped with no calendars (an empty list, not null)", step, h)
		}
	}
	check("logged out")
	e.signIn(t)
	check("logged in")
	s := e.serve(t)
	s.next(t, true)
	if h := e.health(t); h.Serve != service.ServeServing || h.Since == nil || len(h.Calendars) != 1 {
		t.Fatalf("serving: %+v", h)
	}
	s.stop(t)
	check("after Serve")
}

// Every field of the render counters is a snake_case key, present when
// zero, and Health carries them.
func TestRenderCountsJSONKeys(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(service.RenderCounts{Undecryptable: 1, Unverified: 2, DuplicateMasters: 3, DroppedAlarms: 4, KeysErrors: []string{"c1"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"undecryptable":1,"unverified":2,"duplicate_masters":3,"dropped_alarms":4,"keys_errors":["c1"]}`; string(b) != want {
		t.Errorf("RenderCounts JSON %s, want %s", b, want)
	}
	e := newEnv(t, protontest.Options{})
	b, err = json.Marshal(e.health(t))
	if err != nil {
		t.Fatal(err)
	}
	var top struct {
		Render map[string]json.RawMessage
		Cals   json.RawMessage `json:"calendars"`
	}
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	if string(top.Render["keys_errors"]) != "[]" || len(top.Render) != 5 || string(top.Cals) != "[]" {
		t.Errorf("Health JSON %s: want render with five keys, keys_errors and calendars as empty lists", b)
	}
}

// Each failure is sorted by what it is made of, not by its text: no retry
// or mapping hides the case.
func TestErrorClass(t *testing.T) {
	t.Parallel()
	ctxEnded := fmt.Errorf("wrapped: %w", api.ErrSessionEnded)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"none", nil, ""},
		{"429", &api.Error{Status: 429, RetryAfter: time.Minute}, "rate-limited"},
		{"503", &api.Error{Status: 503}, "proton-unavailable"},
		{"500 wrapped", fmt.Errorf("listing: %w", &api.Error{Status: 500}), "proton-unavailable"},
		{"network", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, "network"},
		{"a person must act", &exitcode.Error{Code: exitcode.MustAct, Err: errors.New("x")}, "session"},
		{"session ended", ctxEnded, "session"},
		{"another 4xx", &api.Error{Status: 422, Code: 9001}, "refused"},
		{"a 404", fmt.Errorf("x: %w", &api.Error{Status: 404}), "refused"},
		{"deferred calendar", &syncer.ResyncDeferredError{Cause: "x", Until: time.Now()}, "deferred"},
		{"cache", &syncer.StoreError{Err: cache.ErrCorrupt}, "cache"},
		{"plain", errors.New("boom"), "other"},
		{"unverified listing", &syncer.UnverifiedError{Rows: 2}, "other"},
		// The pass-level errors the service maps keep their class.
		{"mapped 503", service.MapError(&api.Error{Status: 503}), "proton-unavailable"},
		{"mapped 429", service.MapError(&api.Error{Status: 429}), "rate-limited"},
		{"mapped 4xx", service.MapError(&api.Error{Status: 400, Code: 2000}), "refused"},
		{"mapped network", service.MapError(&net.OpError{Op: "dial", Err: errors.New("down")}), "network"},
		{"mapped cache", service.MapError(&syncer.StoreError{Err: cache.ErrCorrupt}), "cache"},
		{"mapped session", service.MapError(api.ErrSessionEnded), "session"},
	} {
		if got := service.ErrorClass(tc.err); got != tc.want {
			t.Errorf("%s: class %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The write gate and why, per calendar, as the keys decided them (M4-R39);
// unknown until the keys were tried.
func TestHealthReportsGatesWithReasons(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	u := e.f.Username
	open := e.f.AddCalendar(u, protontest.Calendar{Name: "Open"})
	feed := e.f.AddCalendar(u, protontest.Calendar{Name: "Feed", Type: 1})
	badSig := e.f.AddCalendar(u, protontest.Calendar{Name: "BadSig"})
	noSig := e.f.AddCalendar(u, protontest.Calendar{Name: "NoSig"})
	viewer := e.f.AddCalendar(u, protontest.Calendar{Name: "Viewer"})
	broken := e.f.AddCalendar(u, protontest.Calendar{Name: "Broken", BrokenPassphrase: true})
	noPrimary := e.f.AddCalendar(u, protontest.Calendar{Name: "NoPrimary", NoPrimaryKey: true})
	e.signIn(t)
	e.calendars(t) // the fake serves a calendar's member from its first bootstrap
	e.f.SetPassphraseSignature(badSig, protontest.PassphraseSignedByStranger)
	e.f.SetPassphraseSignature(noSig, protontest.PassphraseUnsigned)
	e.f.SetPermissions(viewer, 96) // a view share: the Write bit (16) off
	s := e.serve(t)
	s.next(t, true)

	h := e.health(t)
	for _, c := range h.Calendars {
		if c.Gate != "unknown" || c.GateReason != "the keys were not loaded yet" {
			t.Errorf("before any read, %s: gate %q (%q), want unknown", c.Name, c.Gate, c.GateReason)
		}
	}
	_ = e.collection(t, open) // loads every calendar's keys
	h = e.health(t)
	for _, tc := range []struct {
		id, gate, reason string
	}{
		{open, "open", ""},
		{feed, "closed", "not a normal calendar (subscribed or holidays)"},
		{badSig, "closed", "the member passphrase signature does not verify"},
		{viewer, "closed", "our member lacks the Write permission"},
		{noSig, "undecided", "the member passphrase signature cannot be checked (none served, or our address key is locked)"},
		{broken, "undecided", "the calendar keys did not unlock"},
		{noPrimary, "undecided", "no usable primary calendar key (none unlocked, or two flagged primary)"},
	} {
		c := calHealth(t, h, tc.id)
		if c.Gate != tc.gate || c.GateReason != tc.reason {
			t.Errorf("%s: gate %q (%q), want %q (%q)", c.Name, c.Gate, c.GateReason, tc.gate, tc.reason)
		}
		if wantKeys := tc.id == broken; (c.KeysError != "") != wantKeys {
			t.Errorf("%s: keys error %q, want one only for the calendar whose keys do not unlock", c.Name, c.KeysError)
		}
	}
	if got := h.Render.KeysErrors; !slices.Equal(got, []string{broken}) {
		t.Errorf("render keys errors %v, want [%s]", got, broken)
	}
	s.stop(t)
}

// A calendar's colour, as Proton serves it, reaches its health (the desktop
// app draws it); a calendar with none has none.
func TestHealthCarriesTheCalendarColour(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	u := e.f.Username
	work := e.f.AddCalendar(u, protontest.Calendar{Name: "Work", Color: "#3F51B5"})
	plain := e.f.AddCalendar(u, protontest.Calendar{Name: "Plain"})
	e.signIn(t)
	s := e.serve(t)
	s.next(t, true)

	h := e.health(t)
	if c := calHealth(t, h, work); c.Color != "#3F51B5" {
		t.Errorf("Work's colour = %q, want #3F51B5", c.Color)
	}
	if c := calHealth(t, h, plain); c.Color != "" {
		t.Errorf("Plain's colour = %q, want none", c.Color)
	}
	s.stop(t)
}

// A calendar's sync state: its last success and lag from the fake clock, and
// the class of a failure that is cleared by the next pass that works.
func TestHealthCarriesTheErrorClass(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	good := e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Good"})
	bad := e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Bad"})
	e.f.AddEvent(good, protontest.Event{UID: "a@x", Start: base, End: base + 3600})
	e.signIn(t)
	e.f.FailNext(http.MethodGet, "/calendar/v1/"+bad+"/events", http.StatusUnprocessableEntity, 2000, 0)
	s := e.serve(t)
	p := s.nextAny(t, true)
	if exitcode.From(p.Err) != exitcode.Partial {
		t.Fatalf("first pass err %v, want partial", p.Err)
	}
	h := e.health(t)
	if h.LastPass == nil || !h.LastPass.OK || h.LastPass.ErrorClass != "" {
		t.Errorf("last pass %+v: a partial pass got through", h.LastPass)
	}
	g, b := calHealth(t, h, good), calHealth(t, h, bad)
	if g.ErrorClass != "" || g.Error != "" || g.Events != 1 || g.SyncedAt == nil || g.LagSeconds == nil {
		t.Errorf("good calendar: %+v", g)
	}
	if b.ErrorClass != "refused" || b.Error == "" || b.SyncedAt != nil || b.LagSeconds != nil {
		t.Errorf("bad calendar: %+v, want class refused, an error and never synced", b)
	}
	e.clk.advance(90 * time.Second)
	if g := calHealth(t, e.health(t), good); g.LagSeconds == nil || *g.LagSeconds != 90 {
		t.Errorf("lag %v, want 90 s of fake time", g.LagSeconds)
	}
	s.next(t, false) // the failure was a one-off: this pass syncs it
	h = e.health(t)
	if b := calHealth(t, h, bad); b.ErrorClass != "" || b.Error != "" || b.SyncedAt == nil {
		t.Errorf("after a good pass: %+v, want no error class", b)
	}
	s.stop(t)
}

// A 9001 is held until what it blocked works again: a write's until a write
// lands, a pass's until a pass gets through. They are told apart.
func TestHumanVerificationIsHeldUntilAWriteLands(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, nil).start(t)
	events := "/calendar/v1/" + r.cal + "/events"
	hv := func() []service.HumanVerification { return r.health(t).HumanVerification }
	if got := hv(); len(got) != 0 {
		t.Fatalf("human verification %+v before anything", got)
	}

	// A write's Sync call is answered 9001.
	r.f.FailNext(http.MethodPut, r.syncPath(), http.StatusUnprocessableEntity, api.CodeHumanVerification, 0)
	_, err := r.put(t, "n@x.ics", newEvent("n@x", "New"), service.Precondition{IfNoneMatchAny: true})
	wantIs(t, err, service.ErrHumanVerification)
	got := hv()
	if len(got) != 1 || got[0].Source != "write" {
		t.Fatalf("human verification %+v, want one from a write", got)
	}
	since := got[0].Since
	// Asked again later: still one, with its first time.
	r.clk.advance(time.Minute)
	r.f.FailNext(http.MethodGet, events, http.StatusUnprocessableEntity, api.CodeHumanVerification, 0)
	_, err = r.put(t, "n@x.ics", newEvent("n@x", "New"), service.Precondition{IfNoneMatchAny: true})
	wantIs(t, err, service.ErrHumanVerification)
	if got := hv(); len(got) != 1 || !got[0].Since.Equal(since) {
		t.Fatalf("human verification %+v, want the first ask's time %v", got, since)
	}
	// A refused write that is no 9001 does not clear it.
	_, err = r.put(t, "n@x.ics", newEvent("n@x", "New"), service.Precondition{IfMatch: `"nope"`})
	if err == nil {
		t.Fatal("a stale If-Match was accepted")
	}
	if got := hv(); len(got) != 1 {
		t.Fatalf("human verification %+v after a write that did not land", got)
	}
	// A pass that gets through does not clear a write's either.
	r.s.next(t, false)
	if got := hv(); len(got) != 1 || got[0].Source != "write" {
		t.Fatalf("human verification %+v after a good pass, want the write's still held", got)
	}
	// A pass's call is answered 9001: a second source.
	second := r.f.AddCalendar(r.f.Username, protontest.Calendar{Name: "Second"})
	r.f.FailNext(http.MethodGet, "/calendar/v1/"+second+"/events", http.StatusUnprocessableEntity, api.CodeHumanVerification, 0)
	p := r.s.nextAny(t, false)
	if exitcode.From(p.Err) != exitcode.Partial {
		t.Fatalf("pass err %v result %+v, want a partial pass", p.Err, p.Result)
	}

	if got := hv(); len(got) != 2 || got[0].Source != "write" || got[1].Source != "sync" {
		t.Fatalf("human verification %+v, want write then sync", got)
	}
	// The next pass gets through: only the sync one clears.
	r.s.next(t, false)
	if got := hv(); len(got) != 1 || got[0].Source != "write" {
		t.Fatalf("human verification %+v after a pass that got through, want the write's only", got)
	}
	// A write lands: it clears.
	if _, err := r.put(t, "n@x.ics", newEvent("n@x", "New"), service.Precondition{IfNoneMatchAny: true}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if got := hv(); len(got) != 0 {
		t.Fatalf("human verification %+v after a write landed", got)
	}
}

// nextAny is next for a pass that may have failed or been partial.
func (s *serving) nextAny(t *testing.T, first bool) service.WatchPass {
	t.Helper()
	if !first {
		s.resume <- struct{}{}
	}
	select {
	case p := <-s.passes:
		return p
	case err := <-s.done:
		t.Fatalf("Serve returned %v before its pass", err)
	}
	return service.WatchPass{}
}

// A pass that got through clears the sync verification even when it was
// partial: here another calendar fails with a plain refusal, no 9001, and
// LastPass says OK.
func TestSyncVerificationClearsOnAPartialPass(t *testing.T) {
	t.Parallel()
	r := newRig(t, protontest.Options{}, nil).start(t)
	second := r.f.AddCalendar(r.f.Username, protontest.Calendar{Name: "Second"})
	path := "/calendar/v1/" + second + "/events"
	r.f.FailNext(http.MethodGet, path, http.StatusUnprocessableEntity, api.CodeHumanVerification, 0)
	r.f.FailNext(http.MethodGet, path, http.StatusBadRequest, 2000, 0)
	r.s.nextAny(t, false)
	if got := r.health(t).HumanVerification; len(got) != 1 || got[0].Source != "sync" {
		t.Fatalf("human verification %+v, want one from a pass", got)
	}
	p := r.s.nextAny(t, false) // partial again, with a 400
	if exitcode.From(p.Err) != exitcode.Partial {
		t.Fatalf("pass err %v, want partial", p.Err)
	}
	h := r.health(t)
	if len(h.HumanVerification) != 0 || h.LastPass == nil || !h.LastPass.OK {
		t.Errorf("after a partial pass without a 9001: %+v, last pass %+v; want it cleared", h.HumanVerification, h.LastPass)
	}
}

// While a pass runs, Health says where it is: the calendar, its mode and
// the events its listing read of those announced; OnPassStart came first.
// Between passes there is no running pass.
func TestHealthReportsTheRunningPass(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	cal := e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	for i := range 150 {
		e.f.AddEvent(cal, protontest.Event{UID: fmt.Sprintf("u%d", i), Start: 1, End: 2})
	}
	e.signIn(t)
	reached, release := make(chan int), make(chan struct{})
	e.f.OnListPage(func(_ string, page int) {
		reached <- page
		<-release
	})
	ctx, cancel := context.WithCancel(t.Context())
	starts := make(chan struct{}, 4)
	passes := make(chan service.WatchPass, 4)
	resume := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.svc.Serve(ctx, service.ServeOptions{
			OnPassStart: func() { starts <- struct{}{} },
			OnPass: func(p service.WatchPass) {
				passes <- p
				select {
				case <-resume:
				case <-ctx.Done():
				}
			},
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve after the cancel = %v, want nil", err)
		}
	})
	wantPage := func(want int) service.PassProgress {
		t.Helper()
		if got := <-reached; got != want {
			t.Fatalf("listing reached page %d, want %d", got, want)
		}
		h := e.health(t)
		if h.Pass == nil {
			t.Fatalf("page %d held: Health.Pass is nil, want the running pass", want)
		}
		return *h.Pass
	}
	p := wantPage(0)
	if n := len(starts); n != 1 { // OnPassStart runs before the pass calls Proton
		t.Errorf("OnPassStart called %d times before the first page, want 1", n)
	}
	if !p.StartedAt.Equal(t0) || p.Calendar != 1 || p.Calendars != 1 || p.CalendarName != "Work" || p.Mode != "initial" ||
		p.LastFullAt != nil || p.EventsFetched != 0 || p.EventsExpected != nil {
		t.Errorf("before the first page: %+v, want started at %v, calendar 1/1 Work, initial, never listed, 0 fetched, no estimate", p, t0)
	}
	release <- struct{}{}
	p = wantPage(1)
	if p.EventsFetched != 100 || p.EventsExpected == nil || *p.EventsExpected != 150 {
		t.Errorf("before the second page: %+v, want 100 fetched of 150", p)
	}
	close(release)
	e.f.OnListPage(nil)
	if pass := <-passes; pass.Err != nil {
		t.Fatalf("pass: %v", pass.Err)
	}
	if h := e.health(t); h.Pass != nil || h.LastPass == nil {
		t.Errorf("after the pass: Pass %+v, LastPass %+v; want no running pass and the last one recorded", h.Pass, h.LastPass)
	}

	// A day later the calendar is listed again: the pass says so, with the
	// last listing's time.
	reached, release = make(chan int), make(chan struct{})
	e.f.OnListPage(func(_ string, page int) {
		if page == 0 {
			reached <- page
			<-release
		}
	})
	e.clk.advance(25 * time.Hour)
	resume <- struct{}{}
	p = wantPage(0)
	if p.Mode != "full" || p.LastFullAt == nil || !p.LastFullAt.Equal(t0) || p.EventsExpected == nil || *p.EventsExpected != 150 {
		t.Errorf("the daily listing: %+v, want full, last listed at %v, the cached 150 expected", p, t0)
	}
	close(release)
	e.f.OnListPage(nil)
	if pass := <-passes; pass.Err != nil {
		t.Fatalf("second pass: %v", pass.Err)
	}
}

// A pass that fails ends like any other: no running pass is left behind
// for the back-off (the window would show it syncing all along).
func TestHealthClearsAFailedPass(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	e.signIn(t)
	e.f.FailNext("GET", "/calendar/v1", 400, 2000, 0)
	ctx, cancel := context.WithCancel(t.Context())
	passes := make(chan service.WatchPass, 1)
	done := make(chan error, 1)
	go func() {
		done <- e.svc.Serve(ctx, service.ServeOptions{OnPass: func(p service.WatchPass) {
			passes <- p
			<-ctx.Done()
		}})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve after the cancel = %v, want nil", err)
		}
	})
	if p := <-passes; p.Err == nil {
		t.Fatal("the pass did not fail (the scenario needs it)")
	}
	if h := e.health(t); h.Pass != nil || h.LastPass == nil || h.LastPass.OK {
		t.Errorf("after a failed pass: Pass %+v, LastPass %+v; want no running pass, the failure recorded", h.Pass, h.LastPass)
	}
}

// The "add invitations to the calendar" setting is read by Serve's pass, at
// the first good pass and every settingsRefresh. A failed read keeps the
// last value and is not retried before the next refresh; an answer without
// the key makes it unknown.
func TestHealthCarriesProtonAddsInvitations(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	e.f.SetAutoImportInvite(ptr(0))
	e.signIn(t)
	s := e.serve(t)
	s.next(t, true)
	if got := e.health(t).ProtonAddsInvitations; got == nil || *got {
		t.Fatalf("after the first pass: %v, want false", got)
	}
	e.f.SetAutoImportInvite(ptr(1))
	e.clk.advance(10*time.Minute + time.Second)
	s.next(t, false)
	if got := e.health(t).ProtonAddsInvitations; got == nil || !*got {
		t.Fatalf("after the refresh: %v, want true", got)
	}
	e.f.SetAutoImportInvite(ptr(0))
	e.f.FailNext(http.MethodGet, "/calendar/v1/user-settings", http.StatusBadRequest, 2000, 0)
	e.clk.advance(10*time.Minute + time.Second)
	calls := e.f.Calls(http.MethodGet, "/calendar/v1/user-settings")
	s.next(t, false)
	if got := e.health(t).ProtonAddsInvitations; got == nil || !*got {
		t.Errorf("after a failed read: %v, want the last value (true)", got)
	}
	if n := e.f.Calls(http.MethodGet, "/calendar/v1/user-settings"); n == calls {
		t.Fatal("the failed pass made no settings call")
	}
	// Within settingsRefresh of the failure, no pass reads again.
	calls = e.f.Calls(http.MethodGet, "/calendar/v1/user-settings")
	e.clk.advance(time.Minute)
	s.next(t, false)
	if n := e.f.Calls(http.MethodGet, "/calendar/v1/user-settings"); n != calls {
		t.Errorf("a pass within settingsRefresh of a failure made %d settings calls", n-calls)
	}
	if got := e.health(t).ProtonAddsInvitations; got == nil || !*got {
		t.Errorf("after the quiet pass: %v, want true", got)
	}
	e.clk.advance(10 * time.Minute)
	s.next(t, false)
	if got := e.health(t).ProtonAddsInvitations; got == nil || *got {
		t.Errorf("after the next read: %v, want false", got)
	}
	// An answer without the key makes the value unknown, not false.
	e.f.SetAutoImportInvite(nil)
	e.clk.advance(10*time.Minute + time.Second)
	s.next(t, false)
	if got := e.health(t).ProtonAddsInvitations; got != nil {
		t.Errorf("after an answer without the key: %v, want nil", *got)
	}
	s.stop(t)
}

// Serve's pass reads whether Proton allows mail, with the "add
// invitations" setting: at the first good pass and every settingsRefresh.
func TestHealthMailAvailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	e.signIn(t)
	s := e.serve(t)
	s.next(t, true)
	if got := e.health(t).MailAvailable; got == nil || !*got {
		t.Fatalf("after the first pass with mail allowed: %v, want true", got)
	}
	e.f.DenyMail(true)
	e.clk.advance(10*time.Minute + time.Second)
	s.next(t, false)
	if got := e.health(t).MailAvailable; got == nil || *got {
		t.Errorf("after the refresh with mail denied: %v, want false", got)
	}
	s.stop(t)
}

// AnswersOn is the account's switch in its state.json.
func TestHealthAnswersOn(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "Work"})
	e.signIn(t)
	s := e.serve(t)
	s.next(t, true)
	if e.health(t).AnswersOn {
		t.Fatal("a new account: AnswersOn true")
	}
	set := func(on bool) {
		if err := store.UpdateState(e.dirs.State, func(st *store.State) error { st.Answers = on; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	if !e.health(t).AnswersOn {
		t.Error("switch on: AnswersOn false")
	}
	set(false)
	if e.health(t).AnswersOn {
		t.Error("switch off: AnswersOn true")
	}
	s.stop(t)
}
