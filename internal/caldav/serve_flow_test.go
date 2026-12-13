package caldav_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// Final review, minor 5: Thunderbird's flow on Serve's own cache handle
// (ruling M3-R6), with readers hammering sync-collection and PROPFIND while
// the passes write: the home set, an empty-token sync, a multiget, then an
// edit and a deletion in Proton, and a delta that holds exactly the edited
// object (a new ETag, the one a multiget serves) and the deleted one as a
// response-level 404; the next delta is empty. Run with -race.
func TestServeFlowOnItsOwnHandle(t *testing.T) {
	t.Parallel()
	var cal, goneID, editID string
	r := newUnsyncedRig(t, func(f *protontest.Fake) {
		cal = f.AddCalendar(f.Username, protontest.Calendar{Name: "Flow"})
		editID = f.AddEvent(cal, protontest.Event{UID: "edit@x", Start: base, End: base + 3600, Card: card("edit@x", "Before", base)})
		goneID = f.AddEvent(cal, protontest.Event{UID: "gone@x", Start: base, End: base + 3600, Card: card("gone@x", "Gone soon", base)})
	})
	// Each pass waits in OnPass until the test takes it: a pass taken after
	// an edit in Proton began after it.
	ctx, cancel := context.WithCancel(t.Context())
	passes, done := make(chan service.WatchPass), make(chan error, 1)
	go func() {
		done <- r.svc.Serve(ctx, service.ServeOptions{OnPass: func(p service.WatchPass) {
			select {
			case passes <- p:
			case <-ctx.Done():
			}
		}})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve after the test cancelled = %v, want nil", err)
		}
	})
	pass := func() {
		t.Helper()
		select {
		case p := <-passes:
			if p.Err != nil {
				t.Fatalf("pass: %v", p.Err)
			}
		case err := <-done:
			t.Fatalf("Serve returned %v", err)
		}
	}
	pass() // the first pass synced the calendar

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if rec := r.do("REPORT", calPath(cal), tbSync(""), "Depth", "1"); rec.Code != http.StatusMultiStatus {
					t.Errorf("background sync-collection: %d", rec.Code)
				}
				rec := r.do("PROPFIND", calPath(cal), `<?xml version="1.0"?><D:propfind xmlns:D="DAV:" xmlns:CS="http://calendarserver.org/ns/"><D:prop><CS:getctag/></D:prop></D:propfind>`, "Depth", "0")
				if rec.Code != http.StatusMultiStatus {
					t.Errorf("background PROPFIND: %d", rec.Code)
				}
			}
		})
	}
	defer func() {
		close(stop)
		wg.Wait()
	}()

	homeSet := r.do("PROPFIND", home, `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:displayname/></D:prop></D:propfind>`, "Depth", "1")
	if homeSet.Code != http.StatusMultiStatus || !strings.Contains(homeSet.Body.String(), "Flow") {
		t.Fatalf("home set: %d\n%s", homeSet.Code, homeSet.Body)
	}
	first := r.syncReport(t, cal, "")
	before, _ := listed(t, first)
	if len(before) != 2 {
		t.Fatalf("empty-token sync lists %v, want edit@x and gone@x", before)
	}
	if d := r.multiget(t, cal, "edit@x", "gone@x").get(t, objPath(cal, "edit@x")).prop(t, nsC, "calendar-data").Text; !strings.Contains(d, "SUMMARY:Before\r\n") {
		t.Fatalf("edit@x before the edit:\n%s", d)
	}

	r.f.UpdateEvent(cal, editID, protontest.Event{UID: "edit@x", Start: base, End: base + 3600, Card: card("edit@x", "After", base)})
	r.f.DeleteEvent(cal, goneID)
	pass() // may have run before the edits
	pass() // began after them

	delta := r.syncReport(t, cal, *first.token)
	changed, deleted := listed(t, delta)
	edited := objPath(cal, "edit@x")
	if len(changed) != 1 || changed[edited] == "" || changed[edited] == before[edited] {
		t.Errorf("delta changed %v, want edit@x alone with a new ETag (was %q)", changed, before[edited])
	}
	if len(deleted) != 1 || deleted[0] != objPath(cal, "gone@x") {
		t.Errorf("delta deleted %v, want gone@x", deleted)
	}
	got := r.multiget(t, cal, "edit@x").get(t, edited)
	if d := got.prop(t, nsC, "calendar-data").Text; !strings.Contains(d, "SUMMARY:After\r\n") {
		t.Errorf("edit@x after the edit:\n%s", d)
	}
	if e := got.prop(t, nsD, "getetag").Text; e != changed[edited] {
		t.Errorf("multiget ETag %q, delta ETag %q", e, changed[edited])
	}
	again, gone := listed(t, r.syncReport(t, cal, *delta.token))
	if len(again) != 0 || len(gone) != 0 {
		t.Errorf("the next delta lists %v, deleted %v; want nothing", again, gone)
	}
}

// Thunderbird's first request: the principal's calendar-user-address-set,
// before any calendar read and with nothing synced. The real service loads
// the account's keys for it, and the hrefs come in Proton's order.
func TestPrincipalAddressSetIsServedBeforeAnyCalendarRead(t *testing.T) {
	t.Parallel()
	r := newUnsyncedRig(t, func(f *protontest.Fake) {
		f.AddAddress(f.Username, "alias@example.org")
		f.SetAddressOrder(f.Username, "alias@example.org")
	})
	ask := `<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-user-address-set/></D:prop></D:propfind>`
	rec := r.do("PROPFIND", principal, ask, "Depth", "0")
	set := parseMS(t, rec).get(t, principal).prop(t, nsC, "calendar-user-address-set")
	var got []string
	for _, k := range set.Kids {
		got = append(got, strings.TrimSpace(k.Text))
	}
	want := []string{"mailto:alias@example.org", "mailto:pcbfake@proton.local", "mailto:second-pcbfake@proton.local"}
	if !slices.Equal(got, want) {
		t.Errorf("hrefs = %v, want %v\n%s", got, want, rec.Body)
	}
}

// SPEC §8.1 (waiting for a login): the principal still answers 207 while
// Serve waits for a login. A PROPFIND naming calendar-user-address-set
// calls Addresses, which answers ErrWaitingForLogin: the property is a 404
// in its propstat, never a failed request.
func TestPrincipalAddressSetWhileWaitingForALogin(t *testing.T) {
	t.Parallel()
	r := newUnsyncedRig(t, func(*protontest.Fake) {})
	if _, err := r.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	states, done := make(chan service.ServeState, 8), make(chan error, 1)
	go func() {
		done <- r.svc.Serve(ctx, service.ServeOptions{WaitForLogin: true, LoginPoll: time.Hour,
			OnState: func(s service.ServeState) { states <- s }})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve after the test cancelled = %v, want nil", err)
		}
	})
	select {
	case s := <-states:
		if s != service.ServeWaitingForLogin {
			t.Fatalf("Serve entered %v, want waiting for a login", s)
		}
	case err := <-done:
		t.Fatalf("Serve returned %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Serve never waited for a login")
	}
	if _, err := r.svc.Addresses(t.Context()); !errors.Is(err, service.ErrWaitingForLogin) {
		t.Errorf("Addresses while waiting = %v, want ErrWaitingForLogin", err)
	}
	ask := `<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-user-address-set/></D:prop></D:propfind>`
	rec := r.do("PROPFIND", principal, ask, "Depth", "0")
	if rec.Code != http.StatusMultiStatus {
		t.Fatalf("PROPFIND on the principal while waiting: %d, want 207\n%s", rec.Code, rec.Body)
	}
	if res := parseMS(t, rec).get(t, principal); !res.missing[n(nsC, "calendar-user-address-set")] {
		t.Errorf("want calendar-user-address-set 404 in its propstat while waiting:\n%s", rec.Body)
	}
}
