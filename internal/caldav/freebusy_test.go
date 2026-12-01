package caldav_test

// free-busy-query (RFC 4791 §7.10) on the stub service; the real service is
// behind TestFreeBusyQueryAgainstTheService.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/caldav"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// freeBusy is a free-busy-query of the time-range with these attributes
// (raw XML).
func freeBusy(attrs string) string {
	return `<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav"><C:time-range ` + attrs + `/></C:free-busy-query>`
}

// fbNow is the clock of the free-busy tests: DTSTAMP 20261231T235900Z.
func fbNow() time.Time { return time.Date(2027, 1, 1, 0, 59, 0, 0, time.FixedZone("CET", 3600)) }

// vfreebusy checks a 200 text/calendar answer and returns its VFREEBUSY's
// lines, but its UID (random), checked present once.
func vfreebusy(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	wantStatus(t, rec, http.StatusOK)
	if ct := rec.Header().Get("Content-Type"); ct != "text/calendar; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
	if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(rec.Body.Len()) {
		t.Errorf("Content-Length %q for %d bytes", cl, rec.Body.Len())
	}
	body := rec.Body.String()
	head := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//pcb//proton-calendar-bridge//EN\r\nBEGIN:VFREEBUSY\r\n"
	tail := "END:VFREEBUSY\r\nEND:VCALENDAR\r\n"
	if !strings.HasPrefix(body, head) || !strings.HasSuffix(body, tail) {
		t.Fatalf("body is not one VFREEBUSY:\n%s", body)
	}
	var out []string
	uids := 0
	for _, l := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(body, head), tail), "\r\n") {
		switch {
		case strings.HasPrefix(l, "UID:") && len(l) > len("UID:"):
			uids++
		case l != "":
			out = append(out, l)
		}
	}
	if uids != 1 {
		t.Errorf("%d UIDs, want 1:\n%s", uids, body)
	}
	return out
}

func wantLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("VFREEBUSY:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestFreeBusyQueryAnswersTheCalendarsBusyTime(t *testing.T) {
	forBases(t, testFreeBusyQueryAnswersTheCalendarsBusyTime)
}

func testFreeBusyQueryAnswersTheCalendarsBusyTime(t *testing.T, b urlBase) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{Now: fbNow})
	// The weekly series (Paris 09:00, so 08:00 UTC) on the 11th and 18th,
	// the January standup on the 15th; February is out of the range.
	rec := do(h, "REPORT", b.calPath(workID), freeBusy(`start="20270110T000000Z" end="20270120T000000Z"`), "Depth", "1")
	wantLines(t, vfreebusy(t, rec), "DTSTAMP:20261231T235900Z", "DTSTART:20270110T000000Z", "DTEND:20270120T000000Z",
		"FREEBUSY:20270111T080000Z/20270111T090000Z", "FREEBUSY:20270115T080000Z/20270115T090000Z",
		"FREEBUSY:20270118T080000Z/20270118T090000Z")
	// Depth infinity reads the same objects; an open range keeps only its given bound.
	rec = do(h, "REPORT", b.calPath(workID), freeBusy(`start="20270201T000000Z"`), "Depth", "infinity")
	wantLines(t, vfreebusy(t, rec), "DTSTAMP:20261231T235900Z", "DTSTART:20270201T000000Z",
		"FREEBUSY:20270215T080000Z/20270215T090000Z")
}

// Depth 0, the default (§7.10), targets the collection, no calendar object:
// a VFREEBUSY without busy time, and no object is read.
func TestFreeBusyQueryAtDepth0HasNoBusyTime(t *testing.T) {
	t.Parallel()
	s := calendarStub()
	h := handler(s, caldav.Options{Now: fbNow})
	for _, depth := range [][]string{nil, {"Depth", "0"}} {
		rec := do(h, "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z" end="20270201T000000Z"`), depth...)
		wantLines(t, vfreebusy(t, rec), "DTSTAMP:20261231T235900Z", "DTSTART:20270101T000000Z", "DTEND:20270201T000000Z")
	}
	if _, reads := s.counts(); reads != 2 { // the calendar's lookup, once a request
		t.Errorf("Depth 0 made %d reads, want 2", reads)
	}
}

// RFC 4791 §7.10's table through the adapter; what the service cannot read
// adds no busy time, and overlapping periods are coalesced.
func TestFreeBusyQueryFollowsTransparencyAndStatus(t *testing.T) {
	t.Parallel()
	obj := func(uid string, lines ...string) service.Object {
		return service.Object{UID: uid, Data: event(uid, lines...)}
	}
	h := handler(queryStub(
		// What cannot be read comes first: it adds nothing and stops nothing.
		obj("mars@x", "DTSTART;TZID=Mars/Olympus:20270115T160000", "DTEND;TZID=Mars/Olympus:20270115T170000"),
		service.Object{UID: "junk@x", Data: []byte("not a calendar")},
		obj("busy@x", "DTSTART:20270115T080000Z", "DTEND:20270115T090000Z"),
		obj("overlap@x", "DTSTART:20270115T083000Z", "DTEND:20270115T100000Z", "STATUS:CONFIRMED"),
		obj("tentative@x", "DTSTART:20270115T090000Z", "DTEND:20270115T110000Z", "STATUS:TENTATIVE"),
		obj("cancelled@x", "DTSTART:20270115T120000Z", "DTEND:20270115T130000Z", "STATUS:CANCELLED"),
		obj("free@x", "DTSTART:20270115T140000Z", "DTEND:20270115T150000Z", "TRANSP:TRANSPARENT"),
		// Floating and all-day times are read in UTC.
		obj("floating@x", "DTSTART:20270115T180000", "DTEND:20270115T190000"),
		obj("allday@x", "DTSTART;VALUE=DATE:20270116", "DTEND;VALUE=DATE:20270117"),
	), caldav.Options{Now: fbNow})
	rec := do(h, "REPORT", calPath(workID), freeBusy(`start="20270115T000000Z" end="20270116T000000Z"`), "Depth", "1")
	wantLines(t, vfreebusy(t, rec), "DTSTAMP:20261231T235900Z", "DTSTART:20270115T000000Z", "DTEND:20270116T000000Z",
		"FREEBUSY:20270115T080000Z/20270115T100000Z", "FREEBUSY;FBTYPE=BUSY-TENTATIVE:20270115T090000Z/20270115T110000Z",
		"FREEBUSY:20270115T180000Z/20270115T190000Z")
	rec = do(h, "REPORT", calPath(workID), freeBusy(`start="20270116T000000Z" end="20270117T000000Z"`), "Depth", "1")
	wantLines(t, vfreebusy(t, rec), "DTSTAMP:20261231T235900Z", "DTSTART:20270116T000000Z", "DTEND:20270117T000000Z",
		"FREEBUSY:20270116T000000Z/20270117T000000Z")
}

// Each answer is a new VFREEBUSY: its UID differs every time.
func TestFreeBusyQueryUIDsAreNew(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	uid := func() string {
		rec := do(h, "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z"`))
		for _, l := range strings.Split(rec.Body.String(), "\r\n") {
			if strings.HasPrefix(l, "UID:") {
				return l
			}
		}
		t.Fatalf("no UID in:\n%s", rec.Body)
		return ""
	}
	if a, b := uid(), uid(); a == b || len(a) < len("UID:")+16 {
		t.Errorf("UIDs %q and %q, want two distinct random ones", a, b)
	}
}

func TestFreeBusyQueryRefusesWhatItCannotAnswer(t *testing.T) {
	t.Parallel()
	s := calendarStub()
	h := handler(s, caldav.Options{})
	for _, tc := range []struct {
		name, body string
		hdr        []string
	}{
		{"no time-range", `<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav"/>`, nil},
		{"two time-ranges", `<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav"><C:time-range start="20270101T000000Z"/>` +
			`<C:time-range end="20270201T000000Z"/></C:free-busy-query>`, nil},
		{"another CalDAV element", `<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav"><C:filter/></C:free-busy-query>`, nil},
		{"no bound", freeBusy(``), nil},
		{"end before start", freeBusy(`start="20270201T000000Z" end="20270101T000000Z"`), nil},
		{"a local time", freeBusy(`start="20270101T000000"`), nil},
		{"a bad Depth", freeBusy(`start="20270101T000000Z"`), []string{"Depth", "2"}},
	} {
		rec := do(h, "REPORT", calPath(workID), tc.body, tc.hdr...)
		if rec.Code != http.StatusBadRequest || rec.Body.Len() != 0 {
			t.Errorf("%s: status %d, body %q; want an empty 400", tc.name, rec.Code, rec.Body)
		}
	}
	if _, reads := s.counts(); reads != 0 {
		t.Errorf("refused requests made %d reads", reads)
	}
	// An extension element is ignored (RFC 4918 §17).
	rec := do(h, "REPORT", calPath(workID), `<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:X="urn:x">`+
		`<X:hint/><C:time-range start="20270215T000000Z" end="20270216T000000Z"/></C:free-busy-query>`, "Depth", "1")
	wantLines(t, vfreebusy(t, rec)[1:], "DTSTART:20270215T000000Z", "DTEND:20270216T000000Z", "FREEBUSY:20270215T080000Z/20270215T090000Z")
}

// Never paged: past maxInstances instances of one event in the range, or
// maxBusyPeriods periods in all, 507 number-of-matches-within-limits
// (§7.10's postcondition).
func TestFreeBusyQueryPastItsLimitsIs507(t *testing.T) {
	t.Parallel()
	const limits = `<D:error xmlns:D="DAV:"><D:number-of-matches-within-limits/></D:error>`
	daily := handler(queryStub(service.Object{UID: "daily@x", Data: event("daily@x", "DTSTART:20270101T080000Z",
		"DTEND:20270101T090000Z", "RRULE:FREQ=DAILY")}), caldav.Options{})
	rec := do(daily, "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z"`), "Depth", "1")
	wantStatus(t, rec, http.StatusInsufficientStorage)
	wantBody(t, rec, limits)
	if got := vfreebusy(t, do(daily, "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z" end="20270103T000000Z"`),
		"Depth", "1")); len(got) != 5 {
		t.Errorf("two days of a daily event: %v", got)
	}
	// 1 000 instances each (at the per-event cap): 100 objects are 100 000
	// periods, the cap; one more is past it.
	many := func(n int) http.Handler {
		objs := make([]service.Object, n)
		for i := range objs {
			uid := "d" + strconv.Itoa(i) + "@x"
			objs[i] = service.Object{UID: uid, Data: event(uid, "DTSTART:20270101T080000Z", "DTEND:20270101T090000Z", "RRULE:FREQ=DAILY;COUNT=1000")}
		}
		return handler(queryStub(objs...), caldav.Options{})
	}
	if got := vfreebusy(t, do(many(100), "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z"`), "Depth", "1")); len(got) != 1002 {
		t.Errorf("100 000 periods: %d lines, want DTSTAMP, DTSTART and 1 000 coalesced periods", len(got))
	}
	rec = do(many(101), "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z"`), "Depth", "1")
	wantStatus(t, rec, http.StatusInsufficientStorage)
	wantBody(t, rec, limits)
}

// A read failure is the service's 503, a calendar gone is 404.
func TestFreeBusyQueryReadFailures(t *testing.T) {
	t.Parallel()
	s := calendarStub()
	s.uidErr = errors.New(secretText)
	rec := do(handler(s, caldav.Options{}), "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z"`), "Depth", "1")
	wantStatus(t, rec, http.StatusServiceUnavailable)
	wantBody(t, rec, "")
	// The listing fails: the read after the calendar's lookup.
	s = calendarStub()
	var mu sync.Mutex
	reads := 0
	s.before = func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if reads++; reads == 2 {
			return errors.New(secretText)
		}
		return nil
	}
	rec = do(handler(s, caldav.Options{}), "REPORT", calPath(workID), freeBusy(`start="20270101T000000Z"`), "Depth", "1")
	wantStatus(t, rec, http.StatusServiceUnavailable)
	wantBody(t, rec, "")
	rec = do(handler(calendarStub(), caldav.Options{}), "REPORT", calPath("never-listed"), freeBusy(`start="20270101T000000Z"`), "Depth", "1")
	wantStatus(t, rec, http.StatusNotFound)
}

// The busy time of the shared rig's daily series: its moved occurrence at
// its own times; on its first day, the series and the other events of the
// day as one period.
func TestFreeBusyQueryAgainstTheService(t *testing.T) {
	r, c := sharedRig(t)
	rec := r.do("REPORT", calPath(c.placeholders), freeBusy(`start="`+stamp(base+day)+`" end="`+stamp(base+2*day)+`"`), "Depth", "1")
	got := vfreebusy(t, rec)
	if len(got) != 4 || got[3] != "FREEBUSY:"+stamp(base+day+1800)+"/"+stamp(base+day+5400) {
		t.Errorf("the series' second day, moved: %v", got)
	}
	rec = r.do("REPORT", calPath(c.placeholders), freeBusy(`start="`+stamp(base)+`" end="`+stamp(base+day)+`"`), "Depth", "1")
	if got = vfreebusy(t, rec); len(got) != 4 || got[3] != "FREEBUSY:"+stamp(base)+"/"+stamp(base+3600) {
		t.Errorf("the series' first day: %v", got)
	}
}
