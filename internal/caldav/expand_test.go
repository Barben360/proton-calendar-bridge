package caldav_test

// expand-property (RFC 3253 §3.8, required by RFC 4791 §7.1).

import (
	"encoding/xml"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/caldav"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// expandProperty is an expand-property of props (raw DAV:property XML).
func expandProperty(props string) string {
	return `<D:expand-property xmlns:D="DAV:">` + props + `</D:expand-property>`
}

// expandedTo decodes the DAV:responses that replaced the hrefs of a
// property's value, in order.
func expandedTo(t *testing.T, prop el, body string) []response {
	t.Helper()
	var out []response
	for _, k := range prop.Kids {
		if k.XMLName != n(nsD, "response") {
			t.Fatalf("%v holds %v, want only responses", prop.XMLName, k.XMLName)
		}
		out = append(out, readResponse(t, k, body))
	}
	return out
}

func TestExpandPropertyReplacesHrefsWithTheirResources(t *testing.T) {
	forBases(t, testExpandPropertyReplacesHrefsWithTheirResources)
}

func testExpandPropertyReplacesHrefsWithTheirResources(t *testing.T, b urlBase) {
	t.Parallel()
	h := handler(newStub(), caldav.Options{})
	body := expandProperty(`<D:property name="current-user-principal">` +
		`<D:property name="calendar-home-set" namespace="urn:ietf:params:xml:ns:caldav"/><D:property name="displayname"/></D:property>` +
		`<D:property name="calendar-home-set" namespace="urn:ietf:params:xml:ns:caldav"><D:property name="owner"/></D:property>` +
		`<D:property name="resourcetype"><D:property name="displayname"/></D:property>` +
		`<D:property name="principal-URL"/>` +
		`<D:property name="getctag" namespace="http://calendarserver.org/ns/"/>`)
	ms := parseMS(t, do(h, "REPORT", b.principal, body))
	if len(ms.responses) != 1 {
		t.Fatalf("%d responses, want the principal's:\n%s", len(ms.responses), ms.raw)
	}
	p := ms.get(t, b.principal)
	// current-user-principal: the principal itself, with its home set and
	// displayname (which it lacks) in a 404 propstat.
	me := expandedTo(t, p.prop(t, nsD, "current-user-principal"), ms.raw)
	if len(me) != 1 || me[0].href != b.principal || me[0].prop(t, nsC, "calendar-home-set").hrefOf(t) != b.home ||
		!me[0].missing[n(nsD, "displayname")] || len(me[0].props) != 1 {
		t.Errorf("current-user-principal expanded to %+v", me)
	}
	// calendar-home-set: the home, whose owner is an href, not expanded further.
	homes := expandedTo(t, p.prop(t, nsC, "calendar-home-set"), ms.raw)
	if len(homes) != 1 || homes[0].href != b.home || homes[0].prop(t, nsD, "owner").hrefOf(t) != b.principal {
		t.Errorf("calendar-home-set expanded to %+v", homes)
	}
	// A value without href is as PROPFIND gives it; a property without
	// nested ones keeps its href.
	wantNames(t, "resourcetype", p.prop(t, nsD, "resourcetype").kidNames(), n(nsD, "collection"), n(nsD, "principal"))
	if got := p.prop(t, nsD, "principal-URL").hrefOf(t); got != b.principal {
		t.Errorf("principal-URL %q", got)
	}
	if !p.missing[n(nsCS, "getctag")] || len(p.missing) != 1 {
		t.Errorf("missing %v, want getctag", p.missing)
	}
}

// The root's current-user-principal is the account's own principal, on the
// compatibility URLs too; it expands there.
func TestExpandPropertyFollowsTheRootToTheAccountsPrincipal(t *testing.T) {
	t.Parallel()
	h := handler(newStub(), caldav.Options{})
	body := expandProperty(`<D:property name="current-user-principal"><D:property name="calendar-home-set" namespace="urn:ietf:params:xml:ns:caldav"/></D:property>`)
	for _, b := range []urlBase{compat, account} {
		ms := parseMS(t, do(h, "REPORT", b.root, body, "Depth", "0"))
		me := expandedTo(t, ms.get(t, b.root).prop(t, nsD, "current-user-principal"), ms.raw)
		if len(me) != 1 || me[0].href != accountPrincipal || me[0].prop(t, nsC, "calendar-home-set").hrefOf(t) != account.home {
			t.Errorf("%s: the root's principal expanded to %+v", b.name, me)
		}
	}
}

// Depth 1 reaches the members PROPFIND lists: a calendar's objects, which
// have no owner.
func TestExpandPropertyAtDepth1(t *testing.T) {
	t.Parallel()
	h := handler(calendarStub(), caldav.Options{})
	body := expandProperty(`<D:property name="owner"><D:property name="principal-URL"/></D:property><D:property name="getetag"/>`)
	ms := parseMS(t, do(h, "REPORT", calPath(workID), body, "Depth", "1"))
	wantHrefs(t, ms, calPath(workID), objPath(workID, januaryUID), objPath(workID, februaryUID), objPath(workID, weeklyUID))
	cal := ms.get(t, calPath(workID))
	owners := expandedTo(t, cal.prop(t, nsD, "owner"), ms.raw)
	if len(owners) != 1 || owners[0].prop(t, nsD, "principal-URL").hrefOf(t) != principal || !cal.missing[n(nsD, "getetag")] {
		t.Errorf("the calendar: owner %+v, missing %v", owners, cal.missing)
	}
	obj := ms.get(t, objPath(workID, januaryUID))
	if obj.prop(t, nsD, "getetag").Text != `"v1-jan@x"` || !obj.missing[n(nsD, "owner")] {
		t.Errorf("an object: %+v", obj)
	}
	// On the home, Depth 1 lists the calendars.
	ms = parseMS(t, do(h, "REPORT", home, body, "Depth", "1"))
	wantHrefs(t, ms, home, calPath(workID), calPath(holID))
	// Depth 0, the default, is the calendar alone.
	if ms := parseMS(t, do(h, "REPORT", calPath(workID), body)); len(ms.responses) != 1 {
		t.Errorf("no Depth: %d responses, want the calendar's", len(ms.responses))
	}
	// calendar-data is rendered when asked, on an object as on a listing.
	data := expandProperty(`<D:property name="calendar-data" namespace="urn:ietf:params:xml:ns:caldav"/>`)
	ms = parseMS(t, do(h, "REPORT", objPath(workID, januaryUID), data))
	if got := ms.get(t, objPath(workID, januaryUID)).prop(t, nsC, "calendar-data").Text; !strings.Contains(got, "SUMMARY:Standup") {
		t.Errorf("calendar-data of the object %q", got)
	}
	ms = parseMS(t, do(h, "REPORT", calPath(workID), data, "Depth", "1"))
	if got := ms.get(t, objPath(workID, januaryUID)).prop(t, nsC, "calendar-data").Text; !strings.Contains(got, "SUMMARY:Standup") {
		t.Errorf("calendar-data in the listing %q", got)
	}
}

func TestExpandPropertyRefusesWhatItCannotAnswer(t *testing.T) {
	t.Parallel()
	s := newStub()
	h := handler(s, caldav.Options{})
	many := strings.Repeat(`<D:property name="getetag"/>`, 65)
	nested := `<D:property name="owner">` + strings.Repeat(`<D:property name="displayname"/>`, 64) + `</D:property>`
	for _, tc := range []struct {
		name, body, depth string
		code              int
	}{
		{"no name", expandProperty(`<D:property/>`), "0", http.StatusBadRequest},
		{"a name that is not an XML name", expandProperty(`<D:property name="a b"/>`), "0", http.StatusBadRequest},
		{"a nested bad name", expandProperty(`<D:property name="owner"><D:property name=""/></D:property>`), "0", http.StatusBadRequest},
		{"a long name", expandProperty(`<D:property name="` + strings.Repeat("a", 257) + `"/>`), "0", http.StatusBadRequest},
		{"a long namespace", expandProperty(`<D:property name="a" namespace="` + strings.Repeat("a", 257) + `"/>`), "0", http.StatusBadRequest},
		{"65 properties", expandProperty(many), "0", http.StatusBadRequest},
		{"65 with the nested ones", expandProperty(nested), "0", http.StatusBadRequest},
		{"Depth 2", expandProperty(`<D:property name="owner"/>`), "2", http.StatusBadRequest},
		{"Depth infinity", expandProperty(`<D:property name="owner"/>`), "infinity", http.StatusForbidden},
	} {
		rec := do(h, "REPORT", home, tc.body, "Depth", tc.depth)
		if rec.Code != tc.code {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.code)
		}
	}
	if _, reads := s.counts(); reads != 0 {
		t.Errorf("refused requests made %d reads", reads)
	}
	if rec := do(h, "REPORT", home, expandProperty(`<D:property name="owner"/>`), "Depth", "infinity"); rec.Body.String() !=
		`<D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>` {
		t.Errorf("Depth infinity: body %q", rec.Body)
	}
	// 64 in all is fine; a name asked twice is answered once; another
	// element is an extension, ignored.
	ok := expandProperty(`<D:property name="owner">` + strings.Repeat(`<D:property name="displayname"/>`, 62) + `</D:property>` +
		`<D:property name="owner"/><X:extra xmlns:X="urn:x"/>`)
	ms := parseMS(t, do(h, "REPORT", home, ok))
	owners := expandedTo(t, ms.get(t, home).prop(t, nsD, "owner"), ms.raw)
	if len(owners) != 1 || !owners[0].missing[n(nsD, "displayname")] || strings.Count(ms.raw, "<D:owner>") != 1 {
		t.Errorf("64 properties:\n%s", ms.raw)
	}
	// Named twice, each time with nested properties: one owner, both asked of it.
	ms = parseMS(t, do(h, "REPORT", home, expandProperty(`<D:property name="owner"><D:property name="principal-URL"/></D:property>`+
		`<D:property name="owner"><D:property name="displayname"/></D:property>`)))
	owners = expandedTo(t, ms.get(t, home).prop(t, nsD, "owner"), ms.raw)
	if len(owners) != 1 || owners[0].prop(t, nsD, "principal-URL").hrefOf(t) != principal || !owners[0].missing[n(nsD, "displayname")] {
		t.Errorf("owner named twice:\n%s", ms.raw)
	}
}

// Every resource advertises expand-property; calendars free-busy-query too.
func TestEveryResourceAdvertisesExpandProperty(t *testing.T) {
	forBases(t, testEveryResourceAdvertisesExpandProperty)
}

func testEveryResourceAdvertisesExpandProperty(t *testing.T, b urlBase) {
	t.Parallel()
	h := handler(newStub(), caldav.Options{})
	ask := `<D:propfind xmlns:D="DAV:"><D:prop><D:supported-report-set/></D:prop></D:propfind>`
	for _, path := range []string{b.root, b.principal, b.home} {
		var reports []xml.Name
		for _, sr := range parseMS(t, do(h, "PROPFIND", path, ask, "Depth", "0")).get(t, path).prop(t, nsD, "supported-report-set").Kids {
			rep, _ := sr.kid(n(nsD, "report"))
			reports = append(reports, rep.kidNames()...)
		}
		wantNames(t, path+" reports", reports, n(nsD, "expand-property"))
		all := parseMS(t, do(h, "PROPFIND", path, `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, "Depth", "0")).get(t, path)
		if _, ok := all.props[n(nsD, "supported-report-set")]; ok {
			t.Errorf("%s: supported-report-set is in allprop", path)
		}
	}
}

// The principal serves the account's addresses as calendar-user-address-set
// (RFC 6638 §2.4.1) on request: mailto: hrefs in the service's order, out of
// allprop; before the keys load the property is a 404 in its propstat.
func TestPrincipalCalendarUserAddressSet(t *testing.T) {
	forBases(t, testPrincipalCalendarUserAddressSet)
}

func testPrincipalCalendarUserAddressSet(t *testing.T, b urlBase) {
	t.Parallel()
	ask := `<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-user-address-set/></D:prop></D:propfind>`
	st := newStub()
	st.addrs = []string{"primary@example.org", "alias@example.org"}
	h := handler(st, caldav.Options{})
	set := parseMS(t, do(h, "PROPFIND", b.principal, ask, "Depth", "0")).get(t, b.principal).prop(t, nsC, "calendar-user-address-set")
	var got []string
	for _, k := range set.Kids {
		if k.XMLName != n(nsD, "href") {
			t.Fatalf("calendar-user-address-set holds %v, want DAV:href", k.XMLName)
		}
		got = append(got, strings.TrimSpace(k.Text))
	}
	if want := []string{"mailto:primary@example.org", "mailto:alias@example.org"}; !slices.Equal(got, want) {
		t.Errorf("hrefs = %v, want %v", got, want)
	}
	all := parseMS(t, do(h, "PROPFIND", b.principal, `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, "Depth", "0")).get(t, b.principal)
	if _, ok := all.props[n(nsC, "calendar-user-address-set")]; ok {
		t.Error("calendar-user-address-set is in allprop")
	}

	// Keys not loaded: a missing property, not a failed request.
	st.addrs, st.addrErr = nil, service.ErrWaitingForLogin
	rec := do(h, "PROPFIND", b.principal, ask, "Depth", "0")
	ms := parseMS(t, rec)
	if r := ms.get(t, b.principal); !r.missing[n(nsC, "calendar-user-address-set")] {
		t.Errorf("want the property 404 in its propstat when Addresses fails:\n%s", rec.Body)
	}
}
