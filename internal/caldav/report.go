package caldav

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// report answers REPORT: sync-collection and free-busy-query on a
// calendar, calendar-multiget and calendar-query on a calendar or an
// object, expand-property on any resource. Any other report, or one of
// ours elsewhere (free-busy-query on an object: RFC 4791 §7.10's 403), is
// 403 supported-report (ruling M3-R23); the service is not asked.
func (s *server) report(w http.ResponseWriter, r *http.Request, t target) {
	body, ok := readBody(w, r, maxQueryBody)
	if !ok {
		return
	}
	root, err := parseXML(body)
	if err != nil {
		badBody(w, err)
		return
	}
	switch {
	case t.kind == kindCalendar && root.name == dav("sync-collection"):
		s.syncCollection(w, r, t, root)
	case (t.kind == kindCalendar || t.kind == kindObject) && root.name == caldav("calendar-multiget"):
		s.multiget(w, r, t, root)
	case (t.kind == kindCalendar || t.kind == kindObject) && root.name == caldav("calendar-query"):
		s.calendarQuery(w, r, t, root)
	case t.kind == kindCalendar && root.name == caldav("free-busy-query"):
		s.freeBusyQuery(w, r, t, root)
	case root.name == dav("expand-property"):
		s.expandProperty(w, r, t, root)
	default:
		forbidden(w, errSupportedReport)
	}
}

// syncCollection answers RFC 6578's report as the service computed the
// changes (ruling M3-R11): changed objects with the asked properties,
// deletions as response-level 404s at the name each object was served at
// (its alias included, ruling M4-R22), and the new token. An empty token lists
// everything; one the service cannot answer from is 403 valid-sync-token.
// Depth is ignored (Thunderbird sends Depth: 1), and so is a DAV:limit: the
// answer is never paged (ruling M3-R23); calendar-data is rendered for the
// first maxCalendarData changed objects only (ruling M3-R35).
func (s *server) syncCollection(w http.ResponseWriter, r *http.Request, t target, root *node) {
	tok, sel := root.child(dav("sync-token")), root.child(dav("prop"))
	if tok == nil || sel == nil {
		empty(w, http.StatusBadRequest)
		return
	}
	if lvl := root.child(dav("sync-level")); lvl != nil {
		// A calendar holds no collection: both levels list the same.
		if v := strings.TrimSpace(string(lvl.text)); v != "1" && v != "infinite" {
			empty(w, http.StatusBadRequest)
			return
		}
	}
	props, err := names(sel)
	if err != nil {
		empty(w, http.StatusBadRequest)
		return
	}
	q := propRequest{props: props}
	c, ok := s.collection(w, r, t.calseg)
	if !ok {
		return
	}
	cs, err := s.api.Changes(r.Context(), c.ID, strings.TrimSpace(string(tok.text)))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ms := newMultistatus()
	deleted := make([]string, len(cs.Deleted))
	for i, o := range cs.Deleted {
		deleted[i] = o.Name
	}
	if q.wants(caldav("calendar-data")) {
		gone, ok := s.withData(w, r, func(res *resource) { res.write(ms, q) }, c.ID, cs.Changed)
		if !ok {
			return
		}
		deleted = append(deleted, gone...) // deleted since the changes were read
	} else {
		for _, o := range cs.Changed {
			s.ns.objectResource(c.ID, o.Name, o.ETag, nil, false).write(ms, q)
		}
	}
	for _, name := range deleted {
		ms.notFound(s.ns.objectHref(c.ID, name))
	}
	ms.syncToken(cs.Token)
	ms.send(w)
}

// multiget answers RFC 4791's calendar-multiget: one response per href, in
// order; an href that names no object of this calendar (missing, another
// calendar's, a name that does not decode) is a response-level 404, never
// an empty propstat (E08 §3.4). At most maxHrefs hrefs, else 413.
// On an object, the one href must name that object (§7.9), else 400.
// calendar-data is returned as asked (§9.6, dataRequest), floating and
// all-day times read in UTC; past maxResponseBytes, 507.
func (s *server) multiget(w http.ResponseWriter, r *http.Request, t target, root *node) {
	var hrefs []string
	for _, k := range root.kids {
		if k.name == dav("href") {
			hrefs = append(hrefs, strings.TrimSpace(string(k.text)))
		}
	}
	switch {
	case len(hrefs) == 0:
		empty(w, http.StatusBadRequest)
		return
	case len(hrefs) > maxHrefs:
		empty(w, http.StatusRequestEntityTooLarge)
		return
	case t.kind == kindObject && !namesObject(hrefs, t):
		empty(w, http.StatusBadRequest)
		return
	}
	q, err := propSelection(root)
	if err != nil {
		empty(w, http.StatusBadRequest)
		return
	}
	data, err := dataRequest(root)
	if err != nil {
		refuse(w, err)
		return
	}
	c, ok := s.collection(w, r, t.calseg)
	if !ok {
		return
	}
	// nameOf[i] is the resource name hrefs[i] names in this calendar, ""
	// if it names nothing of it; the service says which object, if any, is
	// served there (aliases included, ruling M4-R6).
	nameOf := make([]string, len(hrefs))
	var names []string
	for i, h := range hrefs {
		u, err := url.Parse(h)
		if err != nil {
			continue
		}
		// An href of another namespace names nothing here.
		if id, ht := resolve(u.Path); accountSpace(id) == s.ns && ht.kind == kindObject && ht.calseg == t.calseg {
			nameOf[i] = ht.name
			names = append(names, ht.name)
		}
	}
	var objs []service.Object
	if len(names) > 0 {
		var err error
		if objs, err = s.api.ObjectsByName(r.Context(), c.ID, names); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	ms := newMultistatus()
	next := 0
	for i, h := range hrefs {
		if nameOf[i] == "" {
			ms.notFound(h)
			continue
		}
		var o service.Object
		if next < len(objs) {
			o = objs[next]
		}
		next++
		if o.Missing || o.Name != nameOf[i] {
			ms.notFound(s.ns.objectHref(c.ID, nameOf[i]))
			continue
		}
		shaped := o.Data
		if q.wants(caldav("calendar-data")) {
			if shaped, ok = shape(w, o.Data, data, time.UTC); !ok {
				return
			}
		}
		s.ns.objectResource(c.ID, o.Name, o.ETag, shaped, true).write(ms, q)
		if ms.b.Len() > s.respCap {
			refuse(w, errTooManyMatches)
			return
		}
	}
	ms.send(w)
}

// namesObject: hrefs is one href naming the object t is.
func namesObject(hrefs []string, t target) bool {
	if len(hrefs) != 1 {
		return false
	}
	u, err := url.Parse(hrefs[0])
	if err != nil {
		return false
	}
	_, ht := resolve(u.Path)
	return ht.kind == kindObject && ht.calseg == t.calseg && ht.name == t.name
}
