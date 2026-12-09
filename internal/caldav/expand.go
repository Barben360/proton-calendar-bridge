package caldav

import (
	"encoding/xml"
	"net/http"
	"net/url"
)

// expansion is one DAV:property of an expand-property (RFC 3253 §3.8): the
// property name and, when it has any, the properties to report of each
// resource an href of its value names.
type expansion struct {
	name   xml.Name
	nested []expansion
}

// expandProperty answers RFC 3253's expand-property (§3.8), which RFC 4791
// §7.1 requires, on any resource: each resource Depth reaches (none or 0:
// the target; 1: its members too, as PROPFIND lists them; infinity is 403
// propfind-finite-depth, as for PROPFIND) gets the properties asked for,
// and every href of a property with nested DAV:property elements becomes
// a DAV:response with those properties of the resource it names.
func (s *server) expandProperty(w http.ResponseWriter, r *http.Request, t target, root *node) {
	var members bool
	switch r.Header.Get("Depth") {
	case "", "0":
	case "1":
		members = true
	case "infinity":
		forbidden(w, errFiniteDepth)
		return
	default:
		empty(w, http.StatusBadRequest)
		return
	}
	budget := maxProps
	tree, err := expansions(root, &budget)
	if err != nil {
		empty(w, http.StatusBadRequest)
		return
	}
	withData := false
	for _, e := range tree {
		withData = withData || e.name == caldav("calendar-data")
	}
	ms := newMultistatus()
	if !s.each(w, r, t, members, withData, false, func(res *resource) { s.expanded(ms, res, tree) }) {
		return
	}
	ms.send(w)
}

// expansions reads the DAV:property children of n, a name given twice
// once with the nested properties of both, counting every one against
// budget: more than maxProps in the whole request, a name that is not an
// XML name, or a name or namespace over maxNameBytes, is errBadRequest. The namespace defaults to DAV:.
// Other children are extensions, ignored (RFC 4918 §17).
func expansions(n *node, budget *int) ([]expansion, error) {
	var out []expansion
	seen := map[xml.Name]int{} // index in out
	for _, k := range n.kids {
		if k.name != dav("property") {
			continue
		}
		if *budget--; *budget < 0 {
			return nil, errBadRequest
		}
		local, ok := k.attr("name")
		space, has := k.attr("namespace")
		if !has {
			space = nsDAV
		}
		if !ok || !ncName(local) || len(local) > maxNameBytes || len(space) > maxNameBytes {
			return nil, errBadRequest
		}
		nested, err := expansions(k, budget)
		if err != nil {
			return nil, err
		}
		name := xml.Name{Space: space, Local: local}
		if i, ok := seen[name]; ok { // named again: one property, every nested one asked
			out[i].nested = append(out[i].nested, nested...)
			continue
		}
		seen[name] = len(out)
		out = append(out, expansion{name: name, nested: nested})
	}
	return out, nil
}

// expanded writes res's response into ms: the properties of tree it has,
// each href of one with nested properties replaced by the response of the
// resource it names (response-level 404 when it names none), the others in
// a 404 propstat.
func (s *server) expanded(ms *multistatus, res *resource, tree []expansion) {
	var found []prop
	var missing []xml.Name
	for _, e := range tree {
		p, ok := res.lookup(e.name)
		if !ok {
			missing = append(missing, e.name)
			continue
		}
		if len(e.nested) > 0 && len(p.hrefs) > 0 {
			var inner multistatus
			for _, h := range p.hrefs {
				if target := s.hrefResource(h); target != nil {
					s.expanded(&inner, target, e.nested)
				} else {
					inner.notFound(h)
				}
			}
			p.inner = inner.b.String()
		}
		found = append(found, p)
	}
	ms.props(res.href, found, missing)
}

// hrefResource is the resource an href of pcb's properties names: the
// principal or the calendar home, of the request's namespace or of the
// account's own (the root's current-user-principal); nil for any other,
// which no property of pcb holds.
func (s *server) hrefResource(href string) *resource {
	u, err := url.Parse(href)
	if err != nil {
		return nil
	}
	id, t := resolve(u.Path)
	sp := accountSpace(id)
	if sp != s.ns && sp != s.own {
		return nil
	}
	switch t.kind {
	case kindPrincipal:
		return sp.principalResource()
	case kindHome:
		return sp.homeResource()
	case kindNone, kindRoot, kindWellKnown, kindCalendar, kindObject:
		// no property of pcb holds such an href
	}
	return nil
}
