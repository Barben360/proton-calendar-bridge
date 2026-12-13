package caldav_test

// calendar-query (RFC 4791 §7.8) and a report's calendar-data (§9.6), on
// the stub service; the real service is behind TestNoctaliaQueryAgainstTheService.

import (
	"encoding/xml"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/caldav"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// noctalia is the calendar-query Noctalia sends (src/calendar/caldav_client.cpp),
// byte for byte: events overlapping [start, end), expanded over it.
func noctalia(start, end string) string {
	return `<?xml version="1.0" encoding="utf-8" ?><C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">` +
		`<D:prop><C:calendar-data><C:expand start="` + start + `" end="` + end + `"/></C:calendar-data></D:prop>` +
		`<C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:time-range start="` + start + `" end="` + end + `"/>` +
		`</C:comp-filter></C:comp-filter></C:filter></C:calendar-query>`
}

// query is a calendar-query asking for props (raw XML inside D:prop) with
// filter (raw XML inside C:filter) and extra elements after it.
func query(props, filter string, extra ...string) string {
	return `<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop>` + props + `</D:prop>` +
		`<C:filter>` + filter + `</C:filter>` + strings.Join(extra, "") + `</C:calendar-query>`
}

// inRange is a VCALENDAR > VEVENT filter on [start, end).
func inRange(start, end string) string {
	return `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:time-range start="` + start + `" end="` + end + `"/></C:comp-filter></C:comp-filter>`
}

// event is a rendered object of one VEVENT of uid with lines.
func event(uid string, lines ...string) []byte {
	all := append([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//pcb//proton-calendar-bridge//EN", "CALSCALE:GREGORIAN",
		"BEGIN:VEVENT", "UID:" + uid, "DTSTAMP:20270101T080000Z"}, lines...)
	return []byte(strings.Join(append(all, "END:VEVENT", "END:VCALENDAR", ""), "\r\n"))
}

// queryStub is the stub whose Work calendar holds objs (UID, data pairs).
func queryStub(objs ...service.Object) *stub {
	s := newStub()
	for i := range objs {
		objs[i].ETag = `"v1-` + objs[i].UID + `"`
	}
	s.objs[workID] = objs
	return s
}

// hrefs lists the paths a multistatus answers, sorted.
func hrefs(ms multistatus) []string {
	out := make([]string, 0, len(ms.byPath))
	for p := range ms.byPath {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func wantHrefs(t *testing.T, ms multistatus, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := hrefs(ms); !slices.Equal(got, want) {
		t.Errorf("responses for %v, want %v\n%s", got, want, ms.raw)
	}
}

var (
	januaryUID  = "jan@x"
	februaryUID = "feb@x"
	weeklyUID   = "weekly@x"
)

func calendarStub() *stub {
	return queryStub(
		service.Object{UID: januaryUID, Data: event(januaryUID, "DTSTART:20270115T080000Z", "DTEND:20270115T090000Z", "SUMMARY:Standup")},
		service.Object{UID: februaryUID, Data: event(februaryUID, "DTSTART:20270215T080000Z", "DTEND:20270215T090000Z", "SUMMARY:Review")},
		service.Object{UID: weeklyUID, Data: event(weeklyUID, "DTSTART;TZID=Europe/Paris:20270104T090000",
			"DTEND;TZID=Europe/Paris:20270104T100000", "RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Weekly")},
	)
}

func TestCalendarQueryAnswersTheObjectsInTheRange(t *testing.T) {
	forBases(t, testCalendarQueryAnswersTheObjectsInTheRange)
}

func testCalendarQueryAnswersTheObjectsInTheRange(t *testing.T, b urlBase) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	ms := parseMS(t, do(h, "REPORT", b.calPath(workID), noctalia("20270115T000000Z", "20270116T000000Z"), "Depth", "1"))
	wantHrefs(t, ms, b.objPath(workID, januaryUID))
	ms = parseMS(t, do(h, "REPORT", b.calPath(workID), noctalia("20270110T000000Z", "20270120T000000Z"), "Depth", "1"))
	wantHrefs(t, ms, b.objPath(workID, januaryUID), b.objPath(workID, weeklyUID))
	// Expanded: one VEVENT per instance in the range, in UTC, no RRULE.
	data := ms.get(t, b.objPath(workID, weeklyUID)).prop(t, nsC, "calendar-data").Text
	if !strings.Contains(data, "DTSTART:20270111T080000Z\r\nDTEND:20270111T090000Z\r\nRECURRENCE-ID:20270111T080000Z\r\n") ||
		!strings.Contains(data, "RECURRENCE-ID:20270118T080000Z\r\n") || strings.Count(data, "BEGIN:VEVENT") != 2 ||
		strings.Contains(data, "RRULE") || strings.Contains(data, "TZID") {
		t.Errorf("expanded calendar-data:\n%s", data)
	}
	// Open at its end: everything from February on.
	ms = parseMS(t, do(h, "REPORT", b.calPath(workID), query(`<D:getetag/>`,
		`<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:time-range start="20270201T000000Z"/></C:comp-filter></C:comp-filter>`),
		"Depth", "1"))
	wantHrefs(t, ms, b.objPath(workID, februaryUID))
	if got := ms.get(t, b.objPath(workID, februaryUID)).prop(t, nsD, "getetag").Text; got != `"v1-feb@x"` {
		t.Errorf("getetag %q", got)
	}
}

// Without expand, calendar-data is the object as served.
func TestCalendarQueryWithoutExpandServesTheObject(t *testing.T) {
	t.Parallel()
	s := calendarStub()
	ms := parseMS(t, do(handler(s, caldav.Options{}), "REPORT", calPath(workID),
		query(`<D:getetag/><C:calendar-data/>`, inRange("20270110T000000Z", "20270120T000000Z")), "Depth", "1"))
	if got := ms.get(t, objPath(workID, weeklyUID)).prop(t, nsC, "calendar-data").Text; got != string(s.objs[workID][2].Data) {
		t.Errorf("calendar-data:\n%q\nwant the object:\n%q", got, s.objs[workID][2].Data)
	}
}

func TestCalendarQueryFiltersOnProperties(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	for _, tc := range []struct {
		name, filter string
		want         []string
	}{
		{"text", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:prop-filter name="SUMMARY">` +
			`<C:text-match>STAND</C:text-match></C:prop-filter></C:comp-filter></C:comp-filter>`, []string{januaryUID}},
		{"octet", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:prop-filter name="SUMMARY">` +
			`<C:text-match collation="i;octet">STAND</C:text-match></C:prop-filter></C:comp-filter></C:comp-filter>`, nil},
		{"collation in any case", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:prop-filter name="SUMMARY">` +
			`<C:text-match collation="I;Octet">STAND</C:text-match></C:prop-filter></C:comp-filter></C:comp-filter>`, nil},
		{"negated", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:prop-filter name="SUMMARY">` +
			`<C:text-match negate-condition="yes">e</C:text-match></C:prop-filter></C:comp-filter></C:comp-filter>`, []string{januaryUID}},
		{"RRULE defined", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:prop-filter name="RRULE"/>` +
			`</C:comp-filter></C:comp-filter>`, []string{weeklyUID}},
		{"no VTODO", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VTODO"/></C:comp-filter>`, nil},
		{"every object", `<C:comp-filter name="VCALENDAR"/>`, []string{januaryUID, februaryUID, weeklyUID}},
	} {
		ms := parseMS(t, do(h, "REPORT", calPath(workID), query(`<D:getetag/>`, tc.filter), "Depth", "1"))
		var want []string
		for _, uid := range tc.want {
			want = append(want, objPath(workID, uid))
		}
		if got := hrefs(ms); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Errorf("%s: responses for %v, want %v", tc.name, got, want)
		}
	}
}

// RFC 4791 §7.8: no Depth is Depth 0, and the collection itself is no
// calendar object: nothing matches.
func TestCalendarQueryAtDepth0OnACalendarMatchesNothing(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	body := query(`<D:getetag/>`, `<C:comp-filter name="VCALENDAR"/>`)
	for _, depth := range [][]string{nil, {"Depth", "0"}} {
		if ms := parseMS(t, do(h, "REPORT", calPath(workID), body, depth...)); len(ms.responses) != 0 {
			t.Errorf("Depth %v: %d responses, want none", depth, len(ms.responses))
		}
	}
	wantStatus(t, do(h, "REPORT", calPath(workID), body, "Depth", "2"), http.StatusBadRequest)
	if ms := parseMS(t, do(h, "REPORT", calPath(workID), body, "Depth", "infinity")); len(ms.responses) != 3 {
		t.Errorf("Depth infinity: %d responses, want the 3 objects", len(ms.responses))
	}
}

func TestCalendarQueryOnAnObjectTestsThatObject(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	p := objPath(workID, januaryUID)
	ms := parseMS(t, do(h, "REPORT", p, query(`<D:getetag/>`, inRange("20270115T000000Z", "20270116T000000Z"))))
	wantHrefs(t, ms, p)
	ms = parseMS(t, do(h, "REPORT", p, query(`<D:getetag/>`, inRange("20270215T000000Z", "20270216T000000Z"))))
	wantHrefs(t, ms)
	wantStatus(t, do(h, "REPORT", objPath(workID, "missing@x"), query(`<D:getetag/>`, `<C:comp-filter name="VCALENDAR"/>`)), http.StatusNotFound)
}

// RFC 4791 §7.3, §9.8: floating and all-day times are read in the
// request's timezone, else in UTC.
func TestCalendarQueryReadsAllDayEventsInTheTimezone(t *testing.T) {
	t.Parallel()
	h := handler(queryStub(service.Object{UID: "day@x", Data: event("day@x", "DTSTART;VALUE=DATE:20270115", "DTEND;VALUE=DATE:20270116")}), caldav.Options{})
	paris := "<C:timezone>BEGIN:VCALENDAR\nBEGIN:VTIMEZONE\nTZID:Europe/Paris\nBEGIN:STANDARD\nDTSTART:19701025T030000\n" +
		"RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\nTZOFFSETFROM:+0200\nTZOFFSETTO:+0100\nEND:STANDARD\nBEGIN:DAYLIGHT\n" +
		"DTSTART:19700329T020000\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\nTZOFFSETFROM:+0100\nTZOFFSETTO:+0200\nEND:DAYLIGHT\n" +
		"END:VTIMEZONE\nEND:VCALENDAR\n</C:timezone>"
	// 2027-01-15 ends at 23:00 UTC in Paris.
	late := inRange("20270115T233000Z", "20270116T003000Z")
	if ms := parseMS(t, do(h, "REPORT", calPath(workID), query(`<D:getetag/>`, late), "Depth", "1")); len(ms.responses) != 1 {
		t.Errorf("in UTC: %d responses, want the all-day event", len(ms.responses))
	}
	if ms := parseMS(t, do(h, "REPORT", calPath(workID), query(`<D:getetag/>`, late, paris), "Depth", "1")); len(ms.responses) != 0 {
		t.Errorf("in Paris: %d responses, want none", len(ms.responses))
	}
}

// The request is checked before the service is asked: each refusal is
// the precondition RFC 4791 §7.8 names for it.
func TestCalendarQueryRefusesWhatItCannotAnswer(t *testing.T) {
	t.Parallel()
	const (
		validFilter     = `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:valid-filter/></D:error>`
		collation       = `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-collation/></D:error>`
		calendarData    = `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:valid-calendar-data/></D:error>`
		calendarDataTyp = `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-calendar-data/></D:error>`
	)
	ev := func(inner string) string {
		return `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">` + inner + `</C:comp-filter></C:comp-filter>`
	}
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"no filter", `<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><D:getetag/></D:prop></C:calendar-query>`,
			http.StatusForbidden, validFilter},
		{"top is not VCALENDAR", query(``, `<C:comp-filter name="VEVENT"/>`), http.StatusForbidden, validFilter},
		{"two top comp-filters", query(``, `<C:comp-filter name="VCALENDAR"/><C:comp-filter name="VCALENDAR"/>`), http.StatusForbidden, validFilter},
		{"VALARM under VCALENDAR", query(``, `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VALARM"/></C:comp-filter>`), http.StatusForbidden, validFilter},
		{"VEVENT under VEVENT", query(``, ev(`<C:comp-filter name="VEVENT"/>`)), http.StatusForbidden, validFilter},
		{"no name", query(``, `<C:comp-filter name="VCALENDAR"><C:comp-filter/></C:comp-filter>`), http.StatusForbidden, validFilter},
		{"time-range on VCALENDAR", query(``, `<C:comp-filter name="VCALENDAR"><C:time-range start="20270101T000000Z"/></C:comp-filter>`),
			http.StatusForbidden, validFilter},
		{"empty time-range", query(``, ev(`<C:time-range/>`)), http.StatusForbidden, validFilter},
		{"time-range not in UTC", query(``, ev(`<C:time-range start="20270101T000000"/>`)), http.StatusForbidden, validFilter},
		{"time-range ends first", query(``, ev(`<C:time-range start="20270102T000000Z" end="20270101T000000Z"/>`)), http.StatusForbidden, validFilter},
		{"is-not-defined and more", query(``, ev(`<C:is-not-defined/><C:time-range start="20270101T000000Z"/>`)), http.StatusForbidden, validFilter},
		{"time-range on SUMMARY", query(``, ev(`<C:prop-filter name="SUMMARY"><C:time-range start="20270101T000000Z"/></C:prop-filter>`)),
			http.StatusForbidden, validFilter},
		{"time-range on an extension property", query(``, ev(`<C:prop-filter name="X-WHEN"><C:time-range start="20270101T000000Z"/></C:prop-filter>`)),
			http.StatusForbidden, `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-filter><C:prop-filter name="X-WHEN"/></C:supported-filter></D:error>`},
		{"unknown filter element", query(``, ev(`<C:prop-match name="SUMMARY"/>`)), http.StatusForbidden, validFilter},
		{"collation", query(``, ev(`<C:prop-filter name="SUMMARY"><C:text-match collation="i;unicode-casemap">a</C:text-match></C:prop-filter>`)),
			http.StatusForbidden, collation},
		{"timezone without observance", query(``, `<C:comp-filter name="VCALENDAR"/>`,
			"<C:timezone>BEGIN:VCALENDAR\nBEGIN:VTIMEZONE\nTZID:Europe/Paris\nEND:VTIMEZONE\nEND:VCALENDAR\n</C:timezone>"),
			http.StatusForbidden, calendarData},
		{"time-range on RECURRENCE-ID", query(``, ev(`<C:prop-filter name="RECURRENCE-ID"><C:time-range start="20270101T000000Z"/></C:prop-filter>`)),
			http.StatusForbidden, validFilter},
		{"too many filters", query(``, ev(strings.Repeat(`<C:prop-filter name="SUMMARY"/>`, 256))), http.StatusRequestEntityTooLarge, ""},
		{"a name over 256 bytes", query(``, ev(`<C:prop-filter name="X-`+strings.Repeat("A", 256)+`"/>`)), http.StatusBadRequest, ""},
		{"jCal", query(`<C:calendar-data content-type="application/calendar+json"/>`, `<C:comp-filter name="VCALENDAR"/>`),
			http.StatusForbidden, calendarDataTyp},
		{"expand without an end", query(`<C:calendar-data><C:expand start="20270101T000000Z"/></C:calendar-data>`, `<C:comp-filter name="VCALENDAR"/>`),
			http.StatusBadRequest, ""},
		{"expand and limit", query(`<C:calendar-data><C:expand start="20270101T000000Z" end="20270102T000000Z"/>`+
			`<C:limit-recurrence-set start="20270101T000000Z" end="20270102T000000Z"/></C:calendar-data>`, `<C:comp-filter name="VCALENDAR"/>`),
			http.StatusBadRequest, ""},
		{"comp not VCALENDAR", query(`<C:calendar-data><C:comp name="VEVENT"/></C:calendar-data>`, `<C:comp-filter name="VCALENDAR"/>`),
			http.StatusBadRequest, ""},
	} {
		s := calendarStub()
		rec := do(handler(s, caldav.Options{}), "REPORT", calPath(workID), tc.body, "Depth", "1")
		if rec.Code != tc.status || rec.Body.String() != tc.want {
			t.Errorf("%s: %d %q, want %d %q", tc.name, rec.Code, rec.Body, tc.status, tc.want)
		}
		if _, reads := s.counts(); reads != 0 {
			t.Errorf("%s: the refused request made %d reads", tc.name, reads)
		}
	}
}

// The report is never paged: past the data cap of matches with
// calendar-data, or of instances in one expanded object, it is 507
// number-of-matches-within-limits (RFC 4791 §7.8's postcondition).
func TestCalendarQueryPastItsLimitsIs507(t *testing.T) {
	t.Parallel()
	const limits = `<D:error xmlns:D="DAV:"><D:number-of-matches-within-limits/></D:error>`
	h := handlerWithDataCap(calendarStub(), caldav.Options{}, 2)
	every := `<C:comp-filter name="VCALENDAR"/>`
	rec := do(h, "REPORT", calPath(workID), query(`<C:calendar-data/>`, every), "Depth", "1")
	wantStatus(t, rec, http.StatusInsufficientStorage)
	wantBody(t, rec, limits)
	if ms := parseMS(t, do(h, "REPORT", calPath(workID), query(`<D:getetag/>`, every), "Depth", "1")); len(ms.responses) != 3 {
		t.Errorf("without calendar-data: %d responses, want the 3 objects", len(ms.responses))
	}
	if ms := parseMS(t, do(h, "REPORT", calPath(workID), query(`<C:calendar-data/>`, inRange("20270101T000000Z", "20270201T000000Z")),
		"Depth", "1")); len(ms.responses) != 2 {
		t.Errorf("2 matches under a cap of 2: %d responses", len(ms.responses))
	}
	daily := handler(queryStub(service.Object{UID: "daily@x", Data: event("daily@x", "DTSTART:20270101T080000Z", "RRULE:FREQ=DAILY")}), caldav.Options{})
	rec = do(daily, "REPORT", calPath(workID), noctalia("20270101T000000Z", "20300101T000000Z"), "Depth", "1")
	wantStatus(t, rec, http.StatusInsufficientStorage)
	wantBody(t, rec, limits)
	if ms := parseMS(t, do(daily, "REPORT", calPath(workID), noctalia("20270101T000000Z", "20270301T000000Z"), "Depth", "1")); len(ms.responses) != 1 {
		t.Errorf("two months of a daily event: %d responses", len(ms.responses))
	}
}

// RFC 4791 §9.6 holds for calendar-multiget too: the calendar-data it asks
// for, expanded or cut.
func TestMultigetServesCalendarDataAsAsked(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	body := `<C:calendar-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-data>` +
		`<C:comp name="VCALENDAR"><C:comp name="VEVENT"><C:prop name="SUMMARY"/><C:prop name="RECURRENCE-ID"/></C:comp></C:comp>` +
		`<C:expand start="20270110T000000Z" end="20270120T000000Z"/></C:calendar-data></D:prop>` +
		`<D:href>` + tbHref(workID, weeklyUID) + `</D:href></C:calendar-multiget>`
	got := parseMS(t, do(h, "REPORT", calPath(workID), body, "Depth", "1")).get(t, objPath(workID, weeklyUID)).prop(t, nsC, "calendar-data").Text
	want := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nRECURRENCE-ID:20270111T080000Z\r\nSUMMARY:Weekly\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nRECURRENCE-ID:20270118T080000Z\r\nSUMMARY:Weekly\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if got != want {
		t.Errorf("calendar-data:\n%q\nwant:\n%q", got, want)
	}
}

// RFC 4791 §7.5.1: the collations are advertised where calendar-query
// applies, and left out of allprop.
func TestSupportedCollationSetIsAdvertisedOutOfAllprop(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	ask := `<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:supported-collation-set/></D:prop></D:propfind>`
	for _, p := range []string{calPath(workID), objPath(workID, januaryUID)} {
		set := parseMS(t, do(h, "PROPFIND", p, ask, "Depth", "0")).get(t, p).prop(t, nsC, "supported-collation-set")
		var got []string
		for _, k := range set.Kids {
			got = append(got, k.Text)
		}
		if !slices.Equal(got, []string{"i;ascii-casemap", "i;octet"}) {
			t.Errorf("%s: collations %v", p, got)
		}
		all := parseMS(t, do(h, "PROPFIND", p, `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, "Depth", "0")).get(t, p)
		if _, ok := all.props[n(nsC, "supported-collation-set")]; ok {
			t.Errorf("%s: supported-collation-set in allprop", p)
		}
	}
}

// Noctalia's request against the real service: the daily series of the
// shared rig, expanded over one day, its override's own times on the day
// it was moved, and no event outside the range.
func TestNoctaliaQueryAgainstTheService(t *testing.T) {
	r, c := sharedRig(t)
	day2 := stamp(base + 2*day)
	ms := parseMS(t, r.do("REPORT", calPath(c.placeholders), noctalia(day2, stamp(base+3*day)), "Depth", "1"))
	wantHrefs(t, ms, objPath(c.placeholders, seriesUID))
	data := ms.get(t, objPath(c.placeholders, seriesUID)).prop(t, nsC, "calendar-data").Text
	if strings.Count(data, "BEGIN:VEVENT") != 1 || !strings.Contains(data, "RECURRENCE-ID:"+day2+"\r\n") ||
		!strings.Contains(data, "SUMMARY:Standup\r\n") || strings.Contains(data, "RRULE") {
		t.Errorf("the series over its third day:\n%s", data)
	}
	ms = parseMS(t, r.do("REPORT", calPath(c.placeholders), noctalia(stamp(base+day), stamp(base+2*day)), "Depth", "1"))
	data = ms.get(t, objPath(c.placeholders, seriesUID)).prop(t, nsC, "calendar-data").Text
	if strings.Count(data, "BEGIN:VEVENT") != 1 || !strings.Contains(data, "DTSTART:"+stamp(base+day+1800)+"\r\n") ||
		!strings.Contains(data, "SUMMARY:Standup moved\r\n") {
		t.Errorf("the series over its second day, moved:\n%s", data)
	}
}

// is-not-defined, param-filter and a DTSTART time-range reach the filter
// the service applies, read from the XML.
func TestCalendarQueryReadsEveryFilterElement(t *testing.T) {
	t.Parallel()
	s := calendarStub()
	s.objs[workID] = append(s.objs[workID], service.Object{UID: "meet@x", ETag: `"v1-meet@x"`, Data: event("meet@x",
		"DTSTART:20270301T080000Z", "LOCATION:Room 1", "ATTENDEE;PARTSTAT=DECLINED:mailto:a@example.org")})
	h := handler(s, caldav.Options{})
	ev := func(inner string) string {
		return `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">` + inner + `</C:comp-filter></C:comp-filter>`
	}
	for _, tc := range []struct {
		name, filter string
		want         []string
	}{
		{"prop not defined", ev(`<C:prop-filter name="LOCATION"><C:is-not-defined/></C:prop-filter>`), []string{januaryUID, februaryUID, weeklyUID}},
		{"param text", ev(`<C:prop-filter name="ATTENDEE"><C:param-filter name="PARTSTAT"><C:text-match>declined</C:text-match>` +
			`</C:param-filter></C:prop-filter>`), []string{"meet@x"}},
		{"param not defined", ev(`<C:prop-filter name="ATTENDEE"><C:param-filter name="PARTSTAT"><C:is-not-defined/>` +
			`</C:param-filter></C:prop-filter>`), nil},
		{"DTSTART of an instance", ev(`<C:prop-filter name="DTSTART"><C:time-range start="20270118T080000Z" end="20270118T080001Z"/>` +
			`</C:prop-filter>`), []string{weeklyUID}},
		{"VEVENT not defined", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:is-not-defined/></C:comp-filter></C:comp-filter>`, nil},
		{"VCALENDAR not defined", `<C:comp-filter name="VCALENDAR"><C:is-not-defined/></C:comp-filter>`, nil},
		{"VALARM", ev(`<C:comp-filter name="VALARM"/>`), nil},
		{"VTODO not defined", `<C:comp-filter name="VCALENDAR"><C:comp-filter name="VTODO"><C:is-not-defined/></C:comp-filter></C:comp-filter>`,
			[]string{januaryUID, februaryUID, weeklyUID, "meet@x"}},
	} {
		ms := parseMS(t, do(h, "REPORT", calPath(workID), query(`<D:getetag/>`, tc.filter), "Depth", "1"))
		var want []string
		for _, uid := range tc.want {
			want = append(want, objPath(workID, uid))
		}
		if got := hrefs(ms); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Errorf("%s: responses for %v, want %v", tc.name, got, want)
		}
	}
}

func TestCalendarQueryCutsCalendarDataAsAsked(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	ask := func(data string) string {
		ms := parseMS(t, do(h, "REPORT", calPath(workID), query(data, inRange("20270115T000000Z", "20270116T000000Z")), "Depth", "1"))
		return ms.get(t, objPath(workID, januaryUID)).prop(t, nsC, "calendar-data").Text
	}
	got := ask(`<C:calendar-data><C:comp name="VCALENDAR"><C:allprop/><C:comp name="VEVENT"><C:prop name="UID"/>` +
		`<C:prop name="SUMMARY" novalue="yes"/></C:comp></C:comp></C:calendar-data>`)
	want := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//pcb//proton-calendar-bridge//EN\r\nCALSCALE:GREGORIAN\r\n" +
		"BEGIN:VEVENT\r\nUID:jan@x\r\nSUMMARY:\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if got != want {
		t.Errorf("allprop and novalue:\n%q\nwant:\n%q", got, want)
	}
	got = ask(`<C:calendar-data><C:comp name="VCALENDAR"><C:allcomp/></C:comp></C:calendar-data>`)
	if !strings.HasPrefix(got, "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:jan@x\r\n") || !strings.Contains(got, "SUMMARY:Standup\r\n") {
		t.Errorf("allcomp keeps the VEVENT whole, no VCALENDAR property:\n%q", got)
	}
}

// A calendar-query reads the service: a service that cannot answer is the
// package's 503 (never a 4xx, ruling M3-R22); an object deleted between
// the listing and the read is left out, never a response without data.
func TestCalendarQueryReadFailuresAndDeletions(t *testing.T) {
	t.Parallel()
	s := calendarStub()
	s.uidErr = errors.New(secretText)
	rec := do(handler(s, caldav.Options{}), "REPORT", calPath(workID), noctalia("20270101T000000Z", "20270301T000000Z"), "Depth", "1")
	wantStatus(t, rec, http.StatusServiceUnavailable)
	if rec.Body.Len() != 0 || rec.Header().Get("Retry-After") != "30" {
		t.Errorf("503 with body %q, Retry-After %q", rec.Body, rec.Header().Get("Retry-After"))
	}
	s = calendarStub()
	s.vanished = map[string]bool{januaryUID: true}
	ms := parseMS(t, do(handler(s, caldav.Options{}), "REPORT", calPath(workID), noctalia("20270101T000000Z", "20270301T000000Z"), "Depth", "1"))
	wantHrefs(t, ms, objPath(workID, februaryUID), objPath(workID, weeklyUID))
	s = calendarStub()
	s.pending[workID] = true
	wantStatus(t, do(handler(s, caldav.Options{}), "REPORT", calPath(workID), noctalia("20270101T000000Z", "20270301T000000Z"), "Depth", "1"),
		http.StatusServiceUnavailable)
}

// RFC 4791 §7.9: on an object, multiget takes the one href of that object.
func TestMultigetOnAnObject(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	p := objPath(workID, januaryUID)
	ms := parseMS(t, do(h, "REPORT", p, tbMultiget(tbHref(workID, januaryUID))))
	wantHrefs(t, ms, p)
	if !strings.Contains(ms.get(t, p).prop(t, nsC, "calendar-data").Text, "SUMMARY:Standup") {
		t.Errorf("multiget on the object:\n%s", ms.raw)
	}
	for _, body := range []string{tbMultiget(tbHref(workID, februaryUID)), tbMultiget(tbHref(workID, januaryUID), tbHref(workID, februaryUID))} {
		wantStatus(t, do(h, "REPORT", p, body), http.StatusBadRequest)
	}
}

// RFC 4791 §7: an object advertises the reports it answers, out of allprop.
func TestObjectsAdvertiseTheirReports(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	p := objPath(workID, januaryUID)
	ask := `<D:propfind xmlns:D="DAV:"><D:prop><D:supported-report-set/></D:prop></D:propfind>`
	var reports []xml.Name
	for _, sr := range parseMS(t, do(h, "PROPFIND", p, ask, "Depth", "0")).get(t, p).prop(t, nsD, "supported-report-set").Kids {
		rep, _ := sr.kid(n(nsD, "report"))
		reports = append(reports, rep.kidNames()...)
	}
	wantNames(t, "object reports", reports, n(nsC, "calendar-multiget"), n(nsC, "calendar-query"), n(nsD, "expand-property"))
	all := parseMS(t, do(h, "PROPFIND", p, `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, "Depth", "0")).get(t, p)
	if _, ok := all.props[n(nsD, "supported-report-set")]; ok {
		t.Error("an object's supported-report-set is in allprop")
	}
}

// Past the response cap, a reshaped report is 507: expanded instances can
// multiply an object far past its size.
func TestReshapedReportsPastTheResponseCapAre507(t *testing.T) {
	t.Parallel()
	h := caldav.HandlerWithResponseCap(oneAccount{api: calendarStub()}, caldav.Options{}, 900)
	rec := do(h, "REPORT", calPath(workID), noctalia("20270101T000000Z", "20270301T000000Z"), "Depth", "1")
	wantStatus(t, rec, http.StatusInsufficientStorage)
	body := `<C:calendar-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-data/></D:prop>` +
		`<D:href>` + tbHref(workID, januaryUID) + `</D:href><D:href>` + tbHref(workID, februaryUID) + `</D:href><D:href>` +
		tbHref(workID, weeklyUID) + `</D:href></C:calendar-multiget>`
	wantStatus(t, do(h, "REPORT", calPath(workID), body, "Depth", "1"), http.StatusInsufficientStorage)
	parseMS(t, do(h, "REPORT", calPath(workID), noctalia("20270115T000000Z", "20270116T000000Z"), "Depth", "1"))
}
