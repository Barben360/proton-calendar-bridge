package caldav

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// RFC 4791's calendar-query (§7.8) and the calendar-data a report asks for
// (§9.6): the request is parsed and checked here, its meaning for
// iCalendar is service.MatchObject and service.ShapeObject.

// maxInstances bounds the instances an expand writes for one object
// (service.MaxSeriesOccurrences, the agenda's): past it, the report is a
// 507 number-of-matches-within-limits.
const maxInstances = service.MaxSeriesOccurrences

// refusal is a request answered with status and, when body is not empty,
// a DAV:error body.
type refusal struct {
	status int
	body   string
}

func (r *refusal) Error() string { return "caldav: request refused with " + http.StatusText(r.status) }

var (
	errMalformed        = &refusal{status: http.StatusBadRequest}
	errFilter           = &refusal{status: http.StatusForbidden, body: errValidFilter}
	errCollation        = &refusal{status: http.StatusForbidden, body: errSupportedCollation}
	errTimezone         = &refusal{status: http.StatusForbidden, body: errValidCalendarData}
	errCalendarDataType = &refusal{status: http.StatusForbidden, body: errSupportedCalendarData}
	errTooManyMatches   = &refusal{status: http.StatusInsufficientStorage, body: errMatchesWithinLimits}
	errFilterTooLarge   = &refusal{status: http.StatusRequestEntityTooLarge}
)

// maxResponseBytes bounds the multistatus of a calendar-query or a
// multiget that reshapes calendar-data (expanded instances can multiply
// an object): past it, 507 number-of-matches-within-limits.
const maxResponseBytes = 64 << 20

// errUnsupportedFilter refuses a prop-filter on prop pcb cannot query,
// naming it (§7.8 supported-filter).
func errUnsupportedFilter(prop string) *refusal {
	var b bytes.Buffer
	b.WriteString(`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-filter><C:prop-filter name="`)
	escape(&b, prop, true)
	b.WriteString(`"/></C:supported-filter></D:error>`)
	return &refusal{status: http.StatusForbidden, body: b.String()}
}

// refuse answers err, a *refusal (anything else is a 400).
func refuse(w http.ResponseWriter, err error) {
	var r *refusal
	if !errors.As(err, &r) {
		r = errMalformed
	}
	if r.body == "" {
		empty(w, r.status)
		return
	}
	xmlError(w, r.status, r.body)
}

// calendarQuery answers calendar-query on a calendar (Depth 0: the
// collection, which is no calendar object, so nothing; 1 or infinity: its
// objects) or on an object (that object). Each object the filter matches
// gets the properties asked for, calendar-data as asked (expanded,
// limited, cut). Floating and all-day times are read in the request's
// timezone, else in UTC: pcb has no calendar-timezone property (§7.3
// leaves the zone to the server). More than the data cap of matches with
// calendar-data, or an expansion past maxInstances, is a 507
// number-of-matches-within-limits, the report's postcondition: the answer
// is never paged.
func (s *server) calendarQuery(w http.ResponseWriter, r *http.Request, t target, root *node) {
	collectionOnly, err := queryDepth(r.Header.Get("Depth"))
	if err != nil {
		refuse(w, err)
		return
	}
	q, data, f, loc, err := parseQuery(root)
	if err != nil {
		refuse(w, err)
		return
	}
	withData := q.wants(caldav("calendar-data"))
	var calID string
	var objs []service.Object
	if t.kind == kindObject {
		c, o, ok := s.object(w, r, t)
		if !ok {
			return
		}
		calID = c.ID
		if service.MatchObject(o.Data, f, loc) {
			objs = []service.Object{o}
		}
	} else {
		c, ok := s.collection(w, r, t.calseg)
		if !ok {
			return
		}
		calID = c.ID
		if !collectionOnly {
			if objs, ok = s.matching(w, r, c.ID, f, loc, withData); !ok {
				return
			}
		}
	}
	if withData && len(objs) > s.dataCap {
		refuse(w, errTooManyMatches)
		return
	}
	ms := newMultistatus()
	for _, o := range objs {
		if !withData {
			s.ns.objectResource(calID, o.Name, o.ETag, nil, false).write(ms, q)
			continue
		}
		shaped, ok := shape(w, o.Data, data, loc)
		if !ok {
			return
		}
		s.ns.objectResource(calID, o.Name, o.ETag, shaped, true).write(ms, q)
		if ms.b.Len() > s.respCap {
			refuse(w, errTooManyMatches)
			return
		}
	}
	ms.send(w)
}

// shape is an object's calendar-data as d asks; an expansion past
// maxInstances is answered 507, the report's postcondition.
func shape(w http.ResponseWriter, data []byte, d service.DataRequest, loc *time.Location) ([]byte, bool) {
	shaped, err := service.ShapeObject(data, d, loc, maxInstances)
	if err != nil {
		refuse(w, errTooManyMatches)
		return nil, false
	}
	return shaped, true
}

// matching lists the objects of calendar calID that match f: rendered
// (eachObject) unless f matches every object, as every object of pcb holds
// a VEVENT, and no calendar-data is asked for.
func (s *server) matching(w http.ResponseWriter, r *http.Request, calID string, f service.CompFilter, loc *time.Location, withData bool) ([]service.Object, bool) {
	if !withData && matchesEveryObject(f) {
		infos, _, err := s.api.Objects(r.Context(), calID)
		if err != nil {
			s.fail(w, r, err)
			return nil, false
		}
		out := make([]service.Object, len(infos))
		for i, o := range infos {
			out[i] = service.Object{UID: o.UID, Name: o.Name, ETag: o.ETag}
		}
		return out, true
	}
	var out []service.Object
	ok := s.eachObject(w, r, calID, func(o service.Object) error {
		if service.MatchObject(o.Data, f, loc) {
			out = append(out, o)
		}
		return nil
	})
	return out, ok
}

// eachObject calls fn on every object of calendar calID, rendered by chunks
// of the data cap; an object gone since the listing is left out. An error
// of fn stops it and is answered (refuse); false when it answered.
func (s *server) eachObject(w http.ResponseWriter, r *http.Request, calID string, fn func(service.Object) error) bool {
	infos, _, err := s.api.Objects(r.Context(), calID)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	for start := 0; start < len(infos); start += s.dataCap {
		if err := r.Context().Err(); err != nil { // the client is gone
			s.fail(w, r, err)
			return false
		}
		chunk := infos[start:min(start+s.dataCap, len(infos))]
		uids := make([]string, len(chunk))
		for i, o := range chunk {
			uids[i] = o.UID
		}
		objs, err := s.api.ObjectsByUID(r.Context(), calID, uids)
		if err != nil {
			s.fail(w, r, err)
			return false
		}
		for _, o := range objs {
			if o.Missing {
				continue
			}
			if err := fn(o); err != nil {
				refuse(w, err)
				return false
			}
		}
	}
	return true
}

// matchesEveryObject: f is VCALENDAR, at most asking for a VEVENT, which
// every object of pcb holds.
func matchesEveryObject(f service.CompFilter) bool {
	if f.NotDefined || f.Range != nil || len(f.Props) > 0 {
		return false
	}
	for _, c := range f.Comps {
		if c.Name != "VEVENT" || c.NotDefined || c.Range != nil || len(c.Props) > 0 || len(c.Comps) > 0 {
			return false
		}
	}
	return true
}

// queryDepth reads a calendar-query's Depth: none is 0 (§7.8); a calendar
// holds no collection, so 1 and infinity are the same. collectionOnly is
// Depth 0.
func queryDepth(depth string) (collectionOnly bool, err error) {
	switch depth {
	case "", "0":
		return true, nil
	case "1", "infinity":
		return false, nil
	}
	return false, errMalformed
}

// parseQuery reads a calendar-query body: the properties asked for (none:
// allprop), the calendar-data request, the filter and the zone.
func parseQuery(root *node) (propRequest, service.DataRequest, service.CompFilter, *time.Location, error) {
	q, err := propSelection(root)
	if err != nil {
		return q, service.DataRequest{}, service.CompFilter{}, nil, errMalformed
	}
	data, err := dataRequest(root)
	if err != nil {
		return q, data, service.CompFilter{}, nil, err
	}
	fn := root.child(caldav("filter"))
	if fn == nil {
		return q, data, service.CompFilter{}, nil, errFilter
	}
	f, err := parseFilter(fn)
	if err != nil {
		return q, data, f, nil, err
	}
	loc := time.UTC
	if tz := root.child(caldav("timezone")); tz != nil {
		if loc, err = service.QueryZone(tz.text); err != nil {
			return q, data, f, nil, errTimezone
		}
	}
	return q, data, f, loc, nil
}

// calDAVKids lists n's children in the CalDAV namespace: elements of
// another namespace are extensions, ignored (RFC 4918 §17).
func calDAVKids(n *node) []*node {
	var out []*node
	for _, k := range n.kids {
		if k.name.Space == nsCalDAV {
			out = append(out, k)
		}
	}
	return out
}

// maxFilterNodes bounds the comp-, prop- and param-filters of one query:
// each is tested on every object, so the count multiplies the work. More
// is 413, as a body too large. Real clients send under ten.
const maxFilterNodes = 256

// parseFilter reads a filter (§9.7): one comp-filter, VCALENDAR.
func parseFilter(n *node) (service.CompFilter, error) {
	kids := calDAVKids(n)
	if len(kids) != 1 || kids[0].name != caldav("comp-filter") {
		return service.CompFilter{}, errFilter
	}
	budget := maxFilterNodes
	return parseCompFilter(kids[0], "", &budget)
}

// filterName reads the name of a filter element, counting it against the
// budget: absent or empty is an invalid filter, over maxNameBytes (it may
// be echoed in a supported-filter body) a 400.
func filterName(n *node, budget *int) (string, error) {
	if *budget--; *budget < 0 {
		return "", errFilterTooLarge
	}
	name, ok := n.attr("name")
	switch {
	case !ok || name == "":
		return "", errFilter
	case len(name) > maxNameBytes:
		return "", errMalformed
	}
	return strings.ToUpper(name), nil
}

// The components a comp-filter may name under each parent (RFC 5545 §3.6):
// a component not listed may appear under any parent but the filter's top
// (an extension component, tested by presence and properties).
var parentOf = map[string][]string{
	"VCALENDAR": {""},
	"VEVENT":    {"VCALENDAR"}, "VTODO": {"VCALENDAR"}, "VJOURNAL": {"VCALENDAR"}, "VFREEBUSY": {"VCALENDAR"}, "VTIMEZONE": {"VCALENDAR"},
	"VALARM":   {"VEVENT", "VTODO"},
	"STANDARD": {"VTIMEZONE"}, "DAYLIGHT": {"VTIMEZONE"},
}

// timed lists the components §9.9 gives a time range to.
var timed = map[string]bool{"VEVENT": true, "VTODO": true, "VJOURNAL": true, "VFREEBUSY": true, "VALARM": true}

// parseCompFilter reads a comp-filter under parent ("" at the top).
func parseCompFilter(n *node, parent string, budget *int) (service.CompFilter, error) {
	name, err := filterName(n, budget)
	if err != nil {
		return service.CompFilter{}, err
	}
	if parents, known := parentOf[name]; known && !slices.Contains(parents, parent) || !known && parent == "" {
		return service.CompFilter{}, errFilter
	}
	f := service.CompFilter{Name: name}
	kids := calDAVKids(n)
	for _, k := range kids {
		switch k.name {
		case caldav("is-not-defined"):
			if len(kids) != 1 {
				return f, errFilter
			}
			f.NotDefined = true
		case caldav("time-range"):
			if f.Range != nil || !timed[name] {
				return f, errFilter
			}
			r, err := parseTimeRange(k, errFilter, true)
			if err != nil {
				return f, err
			}
			f.Range = &r
		case caldav("prop-filter"):
			pf, err := parsePropFilter(k, budget)
			if err != nil {
				return f, err
			}
			f.Props = append(f.Props, pf)
		case caldav("comp-filter"):
			cf, err := parseCompFilter(k, name, budget)
			if err != nil {
				return f, err
			}
			f.Comps = append(f.Comps, cf)
		default:
			return f, errFilter
		}
	}
	return f, nil
}

// dated lists the properties RFC 4791 §9.9 defines a prop-filter's
// time-range for; it is not defined for any other.
var dated = map[string]bool{
	"COMPLETED": true, "CREATED": true, "DTEND": true, "DTSTAMP": true, "DTSTART": true, "DUE": true, "LAST-MODIFIED": true,
}

// parsePropFilter reads a prop-filter (§9.7.2). A time-range on a property
// that is not dated is an invalid filter (§7.8's example), on an extension
// property one pcb does not support.
func parsePropFilter(n *node, budget *int) (service.PropFilter, error) {
	name, err := filterName(n, budget)
	if err != nil {
		return service.PropFilter{}, err
	}
	f := service.PropFilter{Name: name}
	kids := calDAVKids(n)
	for _, k := range kids {
		switch k.name {
		case caldav("is-not-defined"):
			if len(kids) != 1 {
				return f, errFilter
			}
			f.NotDefined = true
		case caldav("time-range"):
			if f.Range != nil || f.Text != nil {
				return f, errFilter
			}
			if !dated[name] {
				if strings.HasPrefix(name, "X-") {
					return f, errUnsupportedFilter(name)
				}
				return f, errFilter
			}
			r, err := parseTimeRange(k, errFilter, true)
			if err != nil {
				return f, err
			}
			f.Range = &r
		case caldav("text-match"):
			if f.Range != nil || f.Text != nil {
				return f, errFilter
			}
			m, err := parseTextMatch(k)
			if err != nil {
				return f, err
			}
			f.Text = &m
		case caldav("param-filter"):
			pf, err := parseParamFilter(k, budget)
			if err != nil {
				return f, err
			}
			f.Params = append(f.Params, pf)
		default:
			return f, errFilter
		}
	}
	return f, nil
}

// parseParamFilter reads a param-filter (§9.7.3).
func parseParamFilter(n *node, budget *int) (service.ParamFilter, error) {
	name, err := filterName(n, budget)
	if err != nil {
		return service.ParamFilter{}, err
	}
	f := service.ParamFilter{Name: name}
	kids := calDAVKids(n)
	if len(kids) > 1 {
		return f, errFilter
	}
	for _, k := range kids {
		switch k.name {
		case caldav("is-not-defined"):
			f.NotDefined = true
		case caldav("text-match"):
			m, err := parseTextMatch(k)
			if err != nil {
				return f, err
			}
			f.Text = &m
		default:
			return f, errFilter
		}
	}
	return f, nil
}

// parseTextMatch reads a text-match (§9.7.5): the collations of §7.5,
// i;ascii-casemap by default, any other is unsupported.
func parseTextMatch(n *node) (service.TextMatch, error) {
	m := service.TextMatch{Text: string(n.text)}
	switch c, _ := n.attr("collation"); strings.ToLower(c) {
	case "", "default", "i;ascii-casemap":
	case "i;octet":
		m.Octet = true
	default:
		return m, errCollation
	}
	switch v, _ := n.attr("negate-condition"); v {
	case "", "no":
	case "yes":
		m.Negate = true
	default:
		return m, errFilter
	}
	return m, nil
}

// utcLayout is a "date with UTC time" (RFC 5545 §3.3.5, form #2).
const utcLayout = "20060102T150405Z"

// parseTimeRange reads a time-range (open: one end may be absent, §9.9)
// or an expand or limit-*-set range (both ends required); a malformed one
// is bad.
func parseTimeRange(n *node, bad error, open bool) (service.TimeRange, error) {
	var r service.TimeRange
	for _, a := range []struct {
		name string
		dst  *time.Time
	}{{"start", &r.Start}, {"end", &r.End}} {
		v, ok := n.attr(a.name)
		if !ok {
			if !open {
				return r, bad
			}
			continue
		}
		t, err := time.Parse(utcLayout, v)
		if err != nil || len(v) != len(utcLayout) {
			return r, bad
		}
		*a.dst = t
	}
	if r.Start.IsZero() && r.End.IsZero() || !r.Start.IsZero() && !r.End.IsZero() && !r.End.After(r.Start) {
		return r, bad
	}
	return r, nil
}

// dataRequest reads the calendar-data of a report's DAV:prop (§9.6): its
// media type, which must be iCalendar 2.0, and which parts to return.
// A malformed request is a 400.
func dataRequest(root *node) (service.DataRequest, error) {
	var d service.DataRequest
	p := root.child(dav("prop"))
	if p == nil {
		return d, nil
	}
	n := p.child(caldav("calendar-data"))
	if n == nil {
		return d, nil
	}
	if ct, ok := n.attr("content-type"); ok && !strings.EqualFold(strings.TrimSpace(ct), "text/calendar") {
		return d, errCalendarDataType
	}
	if v, ok := n.attr("version"); ok && strings.TrimSpace(v) != "2.0" {
		return d, errCalendarDataType
	}
	for _, k := range calDAVKids(n) {
		switch k.name {
		case caldav("comp"):
			if d.Comp != nil {
				return d, errMalformed
			}
			c, err := parseCompSelect(k)
			if err != nil || c.Name != "VCALENDAR" {
				return d, errMalformed
			}
			d.Comp = &c
		case caldav("expand"), caldav("limit-recurrence-set"):
			if d.Expand != nil || d.Limit != nil {
				return d, errMalformed
			}
			r, err := parseTimeRange(k, errMalformed, false)
			if err != nil {
				return d, err
			}
			if k.name == caldav("expand") {
				d.Expand = &r
			} else {
				d.Limit = &r
			}
		case caldav("limit-freebusy-set"):
			// pcb serves no VFREEBUSY: checked, nothing to limit.
			if _, err := parseTimeRange(k, errMalformed, false); err != nil {
				return d, err
			}
		default:
			return d, errMalformed
		}
	}
	return d, nil
}

// parseCompSelect reads a comp (§9.6.1): allprop or props, allcomp or
// comps.
func parseCompSelect(n *node) (service.CompSelect, error) {
	name, ok := n.attr("name")
	if !ok || name == "" {
		return service.CompSelect{}, errMalformed
	}
	c := service.CompSelect{Name: strings.ToUpper(name)}
	for _, k := range calDAVKids(n) {
		switch k.name {
		case caldav("allprop"):
			c.AllProps = true
		case caldav("prop"):
			name, ok := k.attr("name")
			if !ok || name == "" {
				return c, errMalformed
			}
			p := service.PropSelect{Name: strings.ToUpper(name)}
			switch v, _ := k.attr("novalue"); v {
			case "", "no":
			case "yes":
				p.NoValue = true
			default:
				return c, errMalformed
			}
			c.Props = append(c.Props, p)
		case caldav("allcomp"):
			c.AllComps = true
		case caldav("comp"):
			sub, err := parseCompSelect(k)
			if err != nil {
				return c, err
			}
			c.Comps = append(c.Comps, sub)
		default:
			return c, errMalformed
		}
	}
	if c.AllProps && len(c.Props) > 0 || c.AllComps && len(c.Comps) > 0 {
		return c, errMalformed
	}
	return c, nil
}
