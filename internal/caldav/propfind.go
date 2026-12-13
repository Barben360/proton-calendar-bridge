package caldav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

var errBadRequest = errors.New("caldav: not a request this server understands")

// propRequest is what a PROPFIND (or a report's prop selection) asks for.
type propRequest struct {
	all   bool       // allprop; props then holds its include list
	names bool       // propname
	props []xml.Name // prop
}

func (q propRequest) wants(name xml.Name) bool { return slices.Contains(q.props, name) }

// maxProps caps the distinct property names a prop or include may list
// (ruling M3-R27): each is written back on every resource, so the list
// bounds the response. Thunderbird asks for 7 at most.
const maxProps = 64

// maxNameBytes caps a requested property's name and namespace: both are
// echoed on every resource, so a client could multiply them by the object
// count (audit surface-I1). Real names are under 40 bytes.
const maxNameBytes = 256

// propSelection reads the prop, allprop or propname child of n; none is
// allprop.
func propSelection(n *node) (propRequest, error) {
	if p := n.child(dav("prop")); p != nil {
		props, err := names(p)
		return propRequest{props: props}, err
	}
	if n.child(dav("propname")) != nil {
		return propRequest{names: true}, nil
	}
	q := propRequest{all: true}
	if inc := n.child(dav("include")); inc != nil {
		var err error
		q.props, err = names(inc)
		return q, err
	}
	return q, nil
}

// names lists the names of n's children, each once; more than maxProps, or
// a name or namespace over maxNameBytes, is errBadRequest.
func names(n *node) ([]xml.Name, error) {
	seen := make(map[xml.Name]bool, len(n.kids))
	out := make([]xml.Name, 0, len(n.kids))
	for _, k := range n.kids {
		if len(k.name.Local) > maxNameBytes || len(k.name.Space) > maxNameBytes {
			return nil, errBadRequest
		}
		if seen[k.name] {
			continue
		}
		if len(out) == maxProps {
			return nil, errBadRequest
		}
		seen[k.name] = true
		out = append(out, k.name)
	}
	return out, nil
}

// parsePropfind reads a PROPFIND body; an empty one is allprop (RFC 4918).
func parsePropfind(body []byte) (propRequest, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return propRequest{all: true}, nil
	}
	root, err := parseXML(body)
	if err != nil {
		return propRequest{}, err
	}
	if root.name != dav("propfind") || root.child(dav("prop")) == nil && root.child(dav("allprop")) == nil && root.child(dav("propname")) == nil {
		return propRequest{}, errBadRequest
	}
	return propSelection(root)
}

// liveProp is a property a resource has; hidden ones are left out of
// allprop.
type liveProp struct {
	prop
	hidden bool
}

// resource is a resource's href and properties, in the order written.
type resource struct {
	href  string
	props []liveProp
}

func (res *resource) add(name xml.Name, inner string) {
	res.props = append(res.props, liveProp{prop: prop{name: name, inner: inner}})
}

// addHref adds a property whose value is the href href.
func (res *resource) addHref(name xml.Name, href string) {
	res.props = append(res.props, liveProp{prop: prop{name: name, inner: hrefXML(href), hrefs: []string{href}}})
}

// addHrefs adds a hidden property (not in allprop, served on request) whose
// value is the hrefs.
func (res *resource) addHrefs(name xml.Name, hrefs []string) {
	var inner strings.Builder
	for _, h := range hrefs {
		inner.WriteString(hrefXML(h))
	}
	res.props = append(res.props, liveProp{prop: prop{name: name, inner: inner.String(), hrefs: hrefs}, hidden: true})
}

func (res *resource) addHidden(name xml.Name, inner string) {
	res.props = append(res.props, liveProp{prop: prop{name: name, inner: inner}, hidden: true})
}

func (res *resource) lookup(name xml.Name) (prop, bool) {
	for _, p := range res.props {
		if p.name == name {
			return p.prop, true
		}
	}
	return prop{}, false
}

// answer splits what q asks of res into found and missing properties.
func (res *resource) answer(q propRequest) (found []prop, missing []xml.Name) {
	switch {
	case q.names:
		for _, p := range res.props {
			found = append(found, prop{name: p.name})
		}
		return found, nil
	case q.all:
		for _, p := range res.props {
			if !p.hidden {
				found = append(found, p.prop)
			}
		}
	}
	for _, name := range q.props {
		p, ok := res.lookup(name)
		switch {
		case !ok:
			missing = append(missing, name)
		case !q.all || res.isHidden(name):
			found = append(found, p)
		}
	}
	return found, missing
}

func (res *resource) isHidden(name xml.Name) bool {
	for _, p := range res.props {
		if p.name == name {
			return p.hidden
		}
	}
	return false
}

func (res *resource) write(ms *multistatus, q propRequest) {
	found, missing := res.answer(q)
	ms.props(res.href, found, missing)
}

// rootResource is the root of namespace sp, naming own's principal: the
// account's own, whatever the namespace (design §4.4).
func rootResource(sp, own space) *resource {
	res := &resource{href: sp.root()}
	res.add(dav("resourcetype"), "<D:collection/>")
	res.addHref(dav("current-user-principal"), own.principal())
	res.addHidden(dav("supported-report-set"), reportExpand)
	return res
}

func (sp space) principalResource() *resource {
	res := &resource{href: sp.principal()}
	res.add(dav("resourcetype"), "<D:collection/><D:principal/>")
	res.addHref(dav("current-user-principal"), sp.principal())
	res.addHref(dav("principal-URL"), sp.principal())
	res.addHref(caldav("calendar-home-set"), sp.home())
	res.addHidden(dav("supported-report-set"), reportExpand)
	return res
}

func (sp space) homeResource() *resource {
	res := &resource{href: sp.home()}
	res.add(dav("resourcetype"), "<D:collection/>")
	res.addHref(dav("current-user-principal"), sp.principal())
	res.addHref(dav("owner"), sp.principal())
	res.addHidden(dav("supported-report-set"), reportExpand)
	return res
}

// The privileges a calendar advertises: read and write when the write gate
// lets us write it (ruling M4-R1: Collection.ReadOnly), else read alone,
// none before the gate was ever decided (M4-R40); a write to a calendar
// decided read only is 403 need-privileges (write.go). read lists
// read-free-busy, which it aggregates (RFC 4791 §6.1.1; RFC 3744 §5.4
// lists contained privileges too).
const (
	readPrivileges  = "<D:privilege><D:read/></D:privilege><D:privilege><C:read-free-busy/></D:privilege>"
	writePrivileges = readPrivileges + "<D:privilege><D:write/></D:privilege><D:privilege><D:write-content/></D:privilege>" +
		"<D:privilege><D:bind/></D:privilege><D:privilege><D:unbind/></D:privilege>"
)

// The reports a resource answers (supported-report-set, RFC 3253 §3.1.5):
// expand-property on every resource (RFC 4791 §7.1), the CalDAV ones on
// calendars and objects (report).
const (
	reportSync     = "<D:supported-report><D:report><D:sync-collection/></D:report></D:supported-report>"
	reportMultiget = "<D:supported-report><D:report><C:calendar-multiget/></D:report></D:supported-report>"
	reportQuery    = "<D:supported-report><D:report><C:calendar-query/></D:report></D:supported-report>"
	reportFreeBusy = "<D:supported-report><D:report><C:free-busy-query/></D:report></D:supported-report>"
	reportExpand   = "<D:supported-report><D:report><D:expand-property/></D:report></D:supported-report>"
)

// collations are the text-match collations calendar-query supports, the
// two RFC 4791 §7.5 requires.
const collations = "<C:supported-collation>i;ascii-casemap</C:supported-collation><C:supported-collation>i;octet</C:supported-collation>"

func (sp space) calendarResource(c service.Collection) *resource {
	res := &resource{href: sp.calendarHref(c.ID)}
	res.add(dav("resourcetype"), "<D:collection/><C:calendar/>")
	if c.Name != "" {
		res.add(dav("displayname"), text(c.Name))
	}
	if c.Color != "" {
		res.add(xml.Name{Space: nsApple, Local: "calendar-color"}, text(c.Color))
	}
	if c.Description != "" {
		res.add(caldav("calendar-description"), text(c.Description))
	}
	res.add(caldav("supported-calendar-component-set"), `<C:comp name="VEVENT"/>`)
	res.add(caldav("supported-calendar-data"), `<C:calendar-data content-type="text/calendar" version="2.0"/>`)
	res.add(dav("supported-report-set"), reportSync+reportMultiget+reportQuery+reportFreeBusy+reportExpand)
	res.addHidden(caldav("supported-collation-set"), collations) // RFC 4791 §7.5.1: not in allprop
	// No decision yet (ruling M4-R40): no set, so a request for it gets it
	// in a 404 propstat, E08's "no decision" (Thunderbird persists a
	// read-only flag and never clears it).
	if !c.PrivilegesUnknown {
		privileges := writePrivileges
		if c.ReadOnly {
			privileges = readPrivileges
		}
		res.add(dav("current-user-privilege-set"), privileges)
	}
	res.add(xml.Name{Space: nsCS, Local: "getctag"}, text(c.CTag))
	res.addHidden(dav("sync-token"), text(c.SyncToken)) // RFC 6578 §4: not in allprop
	res.addHref(dav("owner"), sp.principal())
	res.addHref(dav("current-user-principal"), sp.principal())
	return res
}

// objectResource is the properties of the object served at name;
// calendar-data only when data was read (never in allprop, RFC 4791 §9.6).
func (sp space) objectResource(calID, name, etag string, data []byte, haveData bool) *resource {
	res := &resource{href: sp.objectHref(calID, name)}
	res.add(dav("resourcetype"), "")
	res.add(dav("getetag"), text(etag))
	res.add(dav("getcontenttype"), componentType)
	// RFC 4791 §7: the reports an object answers, advertised there too;
	// out of allprop, which would carry them on every object of a listing.
	// free-busy-query is 403 on an object (§7.10).
	res.addHidden(dav("supported-report-set"), reportMultiget+reportQuery+reportExpand)
	res.addHidden(caldav("supported-collation-set"), collations) // calendar-query applies to an object too
	if haveData {
		res.addHidden(caldav("calendar-data"), text(string(data)))
	}
	return res
}

// propfind answers PROPFIND at Depth 0 or 1; infinity (or no Depth, which
// means infinity) is 403 propfind-finite-depth.
func (s *server) propfind(w http.ResponseWriter, r *http.Request, t target) {
	depth := r.Header.Get("Depth")
	switch depth {
	case "0", "1":
	case "", "infinity":
		forbidden(w, errFiniteDepth)
		return
	default:
		empty(w, http.StatusBadRequest)
		return
	}
	body, ok := readBody(w, r, maxQueryBody)
	if !ok {
		return
	}
	q, err := parsePropfind(body)
	if err != nil {
		badBody(w, err)
		return
	}
	ms := newMultistatus()
	if !s.each(w, r, t, depth == "1", q.wants(caldav("calendar-data")), q.wants(caldav("calendar-user-address-set")), func(res *resource) { res.write(ms, q) }) {
		return
	}
	ms.send(w)
}

// each calls emit on the resource t names and, with members, on its
// members as PROPFIND Depth 1 lists them; an object carries calendar-data
// when withData (a listed one up to the data cap, withData). False when it
// answered a failure itself.
func (s *server) each(w http.ResponseWriter, r *http.Request, t target, members, withData, addrs bool, emit func(*resource)) bool {
	switch t.kind {
	case kindRoot:
		emit(rootResource(s.ns, s.own))
	case kindPrincipal:
		res := s.ns.principalResource()
		if addrs {
			// Not loaded (or any failure): the property stays missing, 404 in
			// its propstat, never a failed request.
			if list, err := s.api.Addresses(r.Context()); err == nil {
				mails := make([]string, len(list))
				for i, a := range list {
					mails[i] = "mailto:" + a
				}
				res.addHrefs(caldav("calendar-user-address-set"), mails)
			}
		}
		emit(res)
	case kindHome:
		// Even at Depth 0 the home set asks the service: while it has synced
		// no calendar yet, the answer is 503, so Thunderbird's detection
		// reports a temporary failure rather than no calendars (ruling
		// M3-R30); a pending calendar is listed once synced (M3-R25).
		colls, err := s.api.Collections(r.Context())
		if err != nil {
			s.fail(w, r, err)
			return false
		}
		synced := slices.DeleteFunc(colls, func(c service.Collection) bool { return c.Pending })
		if len(synced) == 0 {
			unavailable(w)
			return false
		}
		emit(s.ns.homeResource())
		if members {
			for _, c := range synced {
				emit(s.ns.calendarResource(c))
			}
		}
	case kindCalendar:
		c, ok := s.collection(w, r, t.calseg)
		if !ok {
			return false
		}
		emit(s.ns.calendarResource(c))
		if members && !s.listObjects(w, r, emit, c, withData) {
			return false
		}
	case kindObject:
		c, o, ok := s.object(w, r, t)
		if !ok {
			return false
		}
		emit(s.ns.objectResource(c.ID, o.Name, o.ETag, o.Data, true))
	case kindNone, kindWellKnown:
		// answered before the PROPFIND and REPORT handlers (a redirect, a 404)
	}
	return true
}

// listObjects emits the calendar's objects: from the listing (no
// decryption) unless calendar-data is asked for, then rendered up to the
// cap (withData); an object gone since the listing is left out.
func (s *server) listObjects(w http.ResponseWriter, r *http.Request, emit func(*resource), c service.Collection, withData bool) bool {
	infos, _, err := s.api.Objects(r.Context(), c.ID)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	if !withData {
		for _, o := range infos {
			emit(s.ns.objectResource(c.ID, o.Name, o.ETag, nil, false))
		}
		return true
	}
	_, ok := s.withData(w, r, emit, c.ID, infos)
	return ok
}
