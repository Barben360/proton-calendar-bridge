package caldav_test

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/caldav"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// fuzzBody serves body with method on the Work calendar and checks what any
// answer must be: a known status; a 207 that is well-formed XML; any other
// body empty or one of the DAV:error preconditions (a 507: the
// postcondition of a calendar-query or a free-busy-query); a 200 a
// free-busy-query's VFREEBUSY.
func fuzzBody(t *testing.T, method, depth string, body []byte) {
	s := newStub()
	s.deltas["tok-1"] = service.ChangeSet{Changed: []service.ObjectInfo{{UID: plainUID, ETag: `"v1-plain"`}}, Deleted: dels("gone@x"), Token: "tok-2"}
	rec := do(handler(s, caldav.Options{}), method, calPath(workID), string(body), "Depth", depth)
	switch rec.Code {
	case http.StatusOK:
		if b := rec.Body.String(); rec.Header().Get("Content-Type") != "text/calendar; charset=utf-8" ||
			!strings.HasPrefix(b, "BEGIN:VCALENDAR\r\n") || !strings.Contains(b, "\r\nBEGIN:VFREEBUSY\r\n") ||
			!strings.HasSuffix(b, "\r\nEND:VFREEBUSY\r\nEND:VCALENDAR\r\n") {
			t.Fatalf("200 with body %q", b)
		}
	case http.StatusMultiStatus:
		d := xml.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
		for {
			_, err := d.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("207 body is not XML: %v\n%s", err, rec.Body)
			}
		}
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		if rec.Body.Len() != 0 {
			t.Fatalf("%d with body %q", rec.Code, rec.Body)
		}
	case http.StatusForbidden:
		switch b := rec.Body.String(); {
		case b == validSyncTokenBody, b == supportedReportBody, b == finiteDepthBody, slices.Contains(queryPreconditions, b):
		case strings.HasPrefix(b, supportedFilterPrefix) && strings.HasSuffix(b, `"/></C:supported-filter></D:error>`):
		default:
			t.Fatalf("403 with body %q", rec.Body)
		}
	case http.StatusInsufficientStorage:
		if rec.Body.String() != `<D:error xmlns:D="DAV:"><D:number-of-matches-within-limits/></D:error>` {
			t.Fatalf("507 with body %q", rec.Body)
		}
	default:
		t.Fatalf("status %d for %q", rec.Code, body)
	}
}

// The preconditions of a calendar-query (RFC 4791 §7.8).
var queryPreconditions = []string{
	`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:valid-filter/></D:error>`,
	`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-collation/></D:error>`,
	`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:valid-calendar-data/></D:error>`,
	`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-calendar-data/></D:error>`,
}

const supportedFilterPrefix = `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-filter><C:prop-filter name="`

func FuzzReportBody(f *testing.F) {
	for _, seed := range []string{
		tbSync(""), tbSync("tok-1"), tbSync("urn:pcb:sync:1:x:1:y"),
		tbMultiget(tbHref(workID, plainUID), tbHref(workID, oddUID), "/x", "%zz", "http://h/"+calPath(workID)+"~.ics"),
		`<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav"/>`,
		noctalia("20270115T000000Z", "20270116T000000Z"),
		query(`<D:getetag/><C:calendar-data><C:comp name="VCALENDAR"><C:allprop/><C:comp name="VEVENT"><C:prop name="SUMMARY" novalue="yes"/>`+
			`</C:comp></C:comp><C:limit-recurrence-set start="20270101T000000Z" end="20270201T000000Z"/></C:calendar-data>`,
			`<C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:prop-filter name="ATTENDEE"><C:text-match collation="i;octet" `+
				`negate-condition="yes">x</C:text-match><C:param-filter name="PARTSTAT"><C:is-not-defined/></C:param-filter></C:prop-filter>`+
				`<C:comp-filter name="VALARM"><C:time-range end="20270201T000000Z"/></C:comp-filter></C:comp-filter></C:comp-filter>`,
			"<C:timezone>BEGIN:VCALENDAR\nBEGIN:VTIMEZONE\nTZID:Europe/Paris\nEND:VTIMEZONE\nEND:VCALENDAR\n</C:timezone>"),
		freeBusy(`start="20270101T000000Z" end="20270201T000000Z"`), freeBusy(`end="20270201T000000Z"`),
		expandProperty(`<D:property name="owner"><D:property name="principal-URL"/></D:property><D:property name="getetag"/>` +
			`<D:property name="calendar-data" namespace="urn:ietf:params:xml:ns:caldav"/>`),
		`<!DOCTYPE x [<!ENTITY e "x">]><sync-collection xmlns="DAV:"><sync-token>&e;</sync-token></sync-collection>`,
		`<sync-collection xmlns="DAV:"><sync-token/><sync-level>infinite</sync-level><prop><getetag/><x:y xmlns:x="u"/></prop></sync-collection>`,
		"", "<", "<a><b><c></c></b></a>",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) { fuzzBody(t, "REPORT", "1", body) })
}

func FuzzPropfindBody(f *testing.F) {
	for _, seed := range []string{
		tbDetect, tbHomeSet, tbServerInfo, tbEtags, "",
		`<D:propfind xmlns:D="DAV:"><D:allprop/><D:include><D:sync-token/></D:include></D:propfind>`,
		`<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>`,
		`<D:propfind xmlns:D="DAV:"><D:prop><x:a xmlns:x="&quot;'&lt;"/><b xmlns=""/></D:prop></D:propfind>`,
		`<!DOCTYPE p SYSTEM "file:///etc/passwd"><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) { fuzzBody(t, "PROPFIND", "1", body) })
}
