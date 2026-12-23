// Package caldav is A1: the bridge's own read-only CalDAV server on top of
// service.API (ruling M3-R5), built to Thunderbird's contract
// (spec/experiments/E08-thunderbird-caldav.md), each request served by the
// API of the account a service.Router chose (design §4.4). It serves, in
// each account's namespace (<base> = service.AccountPath(<local-id>),
// /dav/<local-id>/):
//
//	<base>                                    PROPFIND: current-user-principal
//	<base>principals/me/                      the principal: calendar-home-set
//	<base>calendars/me/                       the home set
//	<base>calendars/me/<calseg>/              a calendar: PROPFIND, REPORT
//	<base>calendars/me/<calseg>/<name>.ics    an object: PROPFIND, GET, HEAD
//
// and in the compatibility namespace, M5's URLs, the same tree under /dav/
// with / as its root, and /.well-known/caldav, 308 to a principal. A
// request is served in the namespace it came on: its hrefs are in it, and
// on an account's URLs only that account's password passes (realm
// "pcb <local-id>"); on the compatibility URLs the password alone chooses
// the account (realm pcb). The root of either namespace and the well-known
// URL point to the account's own principal, so a new setup ends on its
// URLs. A first segment under /dav/ that is not a local ID (8 lowercase hex
// digits) is outside every account's namespace: a compatibility path.
//
// calseg is the first 16 hex digits of sha256 of the calendar's ID. name is
// the one name the service serves the object at (service.ObjectsByName):
// the name a client created it at (an alias, ruling M4-R6), else the UID
// when it is made of [A-Za-z0-9._@-] (1 to 200 bytes), else "~" and the UID
// in unpadded base64url (ruling M3-R13), or "~~" and the UID in unpadded
// base64url when another object's alias holds that name (ruling M4-R38).
// An object also answers PUT and DELETE (write.go, M4); PROPPATCH and
// MKCALENDAR are 405.
//
// Every method but OPTIONS needs a client's app password (Basic, any
// username), checked by the Router before anything else. A service that
// cannot answer (logged out, waiting for a login, parked, no cache, Proton
// or session failure) is a 503 with Retry-After: 30, never a 4xx (ruling
// M3-R22: a 4xx disables the calendar in Thunderbird, a 5xx is temporary).
// No body carries error text.
package caldav

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

const (
	wellKnownPath = "/.well-known/caldav"
	compatSpace   = space("/dav/") // the compatibility namespace
	principalPath = string(compatSpace) + "principals/me/"
	homePath      = string(compatSpace) + "calendars/me/"

	// davClasses never names calendar-schedule or calendar-auto-schedule:
	// Thunderbird would stop sending invitations itself (E08 §5.1). Only an
	// account that answers invitations adds calendar-auto-schedule.
	davClasses   = "1, 3, calendar-access"
	autoSchedule = "calendar-auto-schedule"
	allowed      = "OPTIONS, GET, HEAD, PUT, DELETE, PROPFIND, REPORT"

	maxBody = 8 << 20 // a PUT's iCalendar, larger: 413
	// maxQueryBody caps a PROPFIND or REPORT body, larger: 413; Thunderbird
	// sends under 100 KB (audit surface-M9).
	maxQueryBody = 1 << 20
	// maxHrefs bounds a calendar-multiget (Thunderbird sends 100); more is
	// 413, the request being too large rather than forbidden.
	maxHrefs = 1000
	// maxCalendarData bounds the objects whose calendar-data one PROPFIND
	// Depth 1 or sync-collection renders (ruling M3-R35): past it, an object
	// keeps its getetag and gets calendar-data in a 404 propstat, and the
	// client multigets it. Thunderbird never asks for calendar-data there.
	maxCalendarData = 1000

	unavailableRetry = 30 * time.Second

	objectType    = "text/calendar; charset=utf-8"
	componentType = "text/calendar; charset=utf-8; component=vevent"
)

// Options configure the handler.
type Options struct {
	// Logger gets a warning for each request the service could not answer
	// (503); nil discards them.
	Logger *slog.Logger
	// Now is the clock of the refusal log's window and of a free-busy
	// answer's DTSTAMP (nil: time.Now).
	Now func() time.Time
}

// Handler serves the calendars of the accounts r routes to over CalDAV. It
// holds no state: every request reads the service.
func Handler(r service.Router, o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &server{router: r, log: o.Logger, dataCap: maxCalendarData, respCap: maxResponseBytes, now: o.Now, refusals: newRefusalLog(o.Now)}
}

// server is the handler; authenticate serves each request on a copy of it
// that holds the request's account (api, own) and namespace (ns).
type server struct {
	router  service.Router
	api     service.API // the account the request was routed to
	ns      space       // the namespace the request came on
	own     space       // the account's own namespace
	log     *slog.Logger
	dataCap int // maxCalendarData (tests lower it)
	respCap int // maxResponseBytes (tests lower it)
	now     func() time.Time
	// refusals deduplicates the refused-write Warn.
	refusals *refusalLog
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions { // no credentials needed (ruling M3-R23)
		// Scheduling is advertised on an account's own URLs only, and only
		// while its answers switch is on: the compatibility URLs choose the
		// account by password, which OPTIONS does not carry.
		classes := davClasses
		if id, _ := resolve(r.URL.Path); id != "" && s.router.AnswersOn(id) {
			classes += ", " + autoSchedule
		}
		w.Header().Set("DAV", classes)
		w.Header().Set("Allow", allowed)
		empty(w, http.StatusOK)
		return
	}
	id, t := resolve(r.URL.Path)
	if id != "" {
		// A request on an account's own URLs may answer an invitation
		// (ruling S4); the compatibility URLs never do. Reads are marked
		// too: the mark selects the bodies, ETags and sync tokens served.
		r = r.WithContext(service.WithAccountURL(r.Context()))
	}
	if rs, ok := s.authenticate(w, r, id); ok {
		rs.serve(w, r, t)
	}
}

// serve answers the authenticated request r for t.
func (s *server) serve(w http.ResponseWriter, r *http.Request, t target) {
	switch {
	case t.kind == kindWellKnown:
		w.Header().Set("Location", s.own.principal())
		empty(w, http.StatusPermanentRedirect)
	case r.Method != "PROPFIND" && r.Method != "REPORT" && r.Method != http.MethodGet && r.Method != http.MethodHead &&
		r.Method != http.MethodPut && r.Method != http.MethodDelete:
		w.Header().Set("Allow", allowed)
		empty(w, http.StatusMethodNotAllowed)
	case t.kind == kindNone:
		empty(w, http.StatusNotFound)
	case (r.Method == http.MethodPut || r.Method == http.MethodDelete) && t.kind != kindObject:
		// A collection is not written to.
		w.Header().Set("Allow", allowed)
		empty(w, http.StatusMethodNotAllowed)
	case r.Method == http.MethodPut:
		s.put(w, r, t)
	case r.Method == http.MethodDelete:
		s.delete(w, r, t)
	case r.Method == "PROPFIND":
		s.propfind(w, r, t)
	case r.Method == "REPORT":
		s.report(w, r, t)
	case t.kind == kindObject:
		s.get(w, r, t)
	default: // GET or HEAD on a collection
		w.Header().Set("Allow", allowed)
		empty(w, http.StatusMethodNotAllowed)
	}
}

// fail answers a service error: ErrInvalidSyncToken is 403 valid-sync-token,
// ErrNoSuchCalendar 404, anything else 503 with Retry-After (ruling M3-R22),
// with a warning unless the calendar is pending (ruling M3-R25), pcb serve
// waits for a login (ruling M5-P8) or the request's context ended (its client is gone, or the server is stopping:
// still a 503, never an empty 200).
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, service.ErrInvalidSyncToken):
		forbidden(w, errValidSyncToken)
	case errors.Is(err, service.ErrNoSuchCalendar):
		empty(w, http.StatusNotFound)
	default:
		s.unavailable(w, r, err)
	}
}

// unavailable answers err, a failure of the service, 503 with Retry-After:
// Proton's own wait when it asked for one (a 429), else unavailableRetry;
// with a warning unless it is expected (the calendar is pending, or pcb
// serve waits for a login: ruling M5-P8) or the request's context ended.
func (s *server) unavailable(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil && !errors.Is(err, service.ErrCalendarPending) && !errors.Is(err, service.ErrWaitingForLogin) {
		// The service's errors are secret-free by contract (service.API).
		s.log.Warn("caldav: the service could not answer", "method", r.Method, "error", err.Error())
	}
	wait := service.ProtonRetryAfter(err)
	if wait <= 0 {
		wait = unavailableRetry
	}
	w.Header().Set("Retry-After", retryAfter(wait))
	empty(w, http.StatusServiceUnavailable)
}

// unavailable answers 503 with the Retry-After a client should wait.
func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", retryAfter(unavailableRetry))
	empty(w, http.StatusServiceUnavailable)
}

// readBody reads the request body, at most limit bytes; it answers 413
// (larger) or 400 itself.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			empty(w, http.StatusRequestEntityTooLarge)
		} else {
			empty(w, http.StatusBadRequest)
		}
		return nil, false
	}
	return body, true
}

// collection finds the calendar of segment seg; it answers the failure
// itself: 503 while it is pending (ruling M3-R25); for a segment no calendar
// has, 503 too while any calendar is pending or none is synced (a first pass
// records the calendars one by one, and a 404 would disable one not
// recorded yet in Thunderbird, E08 §2.2), else 404 (ruling M3-R35).
func (s *server) collection(w http.ResponseWriter, r *http.Request, seg string) (service.Collection, bool) {
	colls, err := s.api.Collections(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return service.Collection{}, false
	}
	pending := false
	for _, c := range colls {
		if calendarSegment(c.ID) == seg {
			if c.Pending {
				unavailable(w)
				return c, false
			}
			return c, true
		}
		pending = pending || c.Pending
	}
	if pending || len(colls) == 0 { // calendars are being recorded
		unavailable(w)
		return service.Collection{}, false
	}
	empty(w, http.StatusNotFound)
	return service.Collection{}, false
}

// withData emits the objects of infos; calendar-data only for the first
// dataCap of them, rendered in one ObjectsByUID (the others answer it in a
// 404 propstat). It returns the names of the objects rendered as missing
// (deleted since infos was read); false when it answered a service failure
// itself.
func (s *server) withData(w http.ResponseWriter, r *http.Request, emit func(*resource), calID string, infos []service.ObjectInfo) ([]string, bool) {
	n := min(len(infos), s.dataCap)
	uids := make([]string, n)
	for i, o := range infos[:n] {
		uids[i] = o.UID
	}
	var gone []string
	if n > 0 {
		objs, err := s.api.ObjectsByUID(r.Context(), calID, uids)
		if err != nil {
			s.fail(w, r, err)
			return nil, false
		}
		for _, o := range objs {
			if o.Missing {
				gone = append(gone, o.Name)
				continue
			}
			emit(s.ns.objectResource(calID, o.Name, o.ETag, o.Data, true))
		}
	}
	for _, o := range infos[n:] {
		emit(s.ns.objectResource(calID, o.Name, o.ETag, nil, false))
	}
	return gone, true
}

// object reads the object served at t's name; it answers the failure
// itself (404 when the name serves no live object).
func (s *server) object(w http.ResponseWriter, r *http.Request, t target) (service.Collection, service.Object, bool) {
	c, ok := s.collection(w, r, t.calseg)
	if !ok {
		return c, service.Object{}, false
	}
	objs, err := s.api.ObjectsByName(r.Context(), c.ID, []string{t.name})
	if err != nil {
		s.fail(w, r, err)
		return c, service.Object{}, false
	}
	if len(objs) != 1 || objs[0].Missing {
		empty(w, http.StatusNotFound)
		return c, service.Object{}, false
	}
	return c, objs[0], true
}

// get answers GET and HEAD on an object: its VCALENDAR as the service
// rendered it, byte for byte.
func (s *server) get(w http.ResponseWriter, r *http.Request, t target) {
	_, o, ok := s.object(w, r, t)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", objectType)
	w.Header().Set("ETag", o.ETag)
	w.Header().Set("Content-Length", strconv.Itoa(len(o.Data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(o.Data)
	}
}

// kind is what a path names.
type kind int

const (
	kindNone kind = iota
	kindRoot
	kindWellKnown
	kindPrincipal
	kindHome
	kindCalendar
	kindObject
)

type target struct {
	kind   kind
	calseg string // kindCalendar, kindObject
	name   string // kindObject: the resource name, decoded
}

// resolve maps a request path (decoded) to the account whose namespace it
// is in ("" for the compatibility one) and what it names there.
// Collections answer with or without their trailing slash.
func resolve(p string) (string, target) {
	if rest, ok := strings.CutPrefix(p, string(compatSpace)); ok {
		id, sub, _ := strings.Cut(rest, "/")
		if isLocalID(id) {
			if sub == "" {
				return id, target{kind: kindRoot}
			}
			// The account's tree is the compatibility one under its base.
			return id, resolveCompat(string(compatSpace) + sub)
		}
	}
	return "", resolveCompat(p)
}

// resolveCompat maps a path of the compatibility namespace to what it
// names.
func resolveCompat(p string) target {
	switch {
	case p == "" || p == "/":
		return target{kind: kindRoot}
	case p == wellKnownPath || p == wellKnownPath+"/":
		return target{kind: kindWellKnown}
	case p == principalPath || p+"/" == principalPath:
		return target{kind: kindPrincipal}
	case p == homePath || p+"/" == homePath:
		return target{kind: kindHome}
	}
	rest, ok := strings.CutPrefix(p, homePath)
	if !ok {
		return target{}
	}
	seg, name, _ := strings.Cut(rest, "/")
	if !isSegment(seg) {
		return target{}
	}
	switch {
	case name == "":
		return target{kind: kindCalendar, calseg: seg}
	case strings.Contains(name, "/"): // nothing is nested in a calendar
		return target{}
	}
	// Which object the name serves, if any, is the service's to say: a
	// client may have chosen it (ruling M4-R6).
	return target{kind: kindObject, calseg: seg, name: name}
}

// calendarSegment is the path segment of calendar id: the first 16 hex
// digits of its sha256.
func calendarSegment(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

func isSegment(s string) bool { return isHex(s, 16) }

// isLocalID reports whether s has the shape of an account's local ID: 8
// lowercase hex digits.
func isLocalID(s string) bool { return isHex(s, 8) }

func isHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}

// space is a URL namespace, by its base: an account's own
// (service.AccountPath) or the compatibility one (compatSpace).
type space string

// accountSpace is the namespace of the account id, the compatibility one
// for "".
func accountSpace(id string) space {
	if id == "" {
		return compatSpace
	}
	return space(service.AccountPath(id))
}

// root is the namespace's root: / for the compatibility one, else its base.
func (sp space) root() string {
	if sp == compatSpace {
		return "/"
	}
	return string(sp)
}

func (sp space) principal() string { return string(sp) + "principals/me/" }

func (sp space) home() string { return string(sp) + "calendars/me/" }

func (sp space) calendarHref(id string) string { return sp.home() + calendarSegment(id) + "/" }

// objectHref is the href of the object served at name in calendar calID,
// the name percent-encoded (a canonical name needs none).
func (sp space) objectHref(calID, name string) string {
	return sp.calendarHref(calID) + url.PathEscape(name)
}
