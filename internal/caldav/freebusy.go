package caldav

import (
	"crypto/rand"
	"net/http"
	"strconv"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// maxBusyPeriods bounds the busy periods a free-busy-query gathers before
// they are coalesced: past it, 507 number-of-matches-within-limits, the
// report's postcondition. A year of twenty meetings a day is 7 300.
const maxBusyPeriods = 100_000

// freeBusyQuery answers RFC 4791's free-busy-query (§7.10) on a calendar:
// 200 with one VFREEBUSY of the busy time of its objects in the request's
// time-range (Depth 1 or infinity; none is 0, which targets the collection,
// no calendar object, so no busy time), by service.ObjectBusy. Floating
// and all-day times are read in UTC: pcb has no calendar-timezone property,
// and §7.3 then leaves the zone to the server. An object whose times
// cannot be read adds nothing. More than maxInstances instances of one
// event in the range, or than maxBusyPeriods periods, is a 507
// number-of-matches-within-limits. The body must hold exactly one
// time-range, else 400. On an object the report is 403 (§7.10), answered
// by report.
func (s *server) freeBusyQuery(w http.ResponseWriter, r *http.Request, t target, root *node) {
	collectionOnly, err := queryDepth(r.Header.Get("Depth"))
	if err != nil {
		refuse(w, err)
		return
	}
	kids := calDAVKids(root)
	if len(kids) != 1 || kids[0].name != caldav("time-range") {
		empty(w, http.StatusBadRequest)
		return
	}
	rng, err := parseTimeRange(kids[0], errMalformed, true)
	if err != nil {
		refuse(w, err)
		return
	}
	c, ok := s.collection(w, r, t.calseg)
	if !ok {
		return
	}
	var busy []service.BusyPeriod
	if !collectionOnly {
		ok := s.eachObject(w, r, c.ID, func(o service.Object) error {
			b, _, err := service.ObjectBusy(o.Data, rng, time.UTC, maxInstances)
			if err != nil {
				return errTooManyMatches
			}
			if busy = append(busy, b...); len(busy) > maxBusyPeriods {
				return errTooManyMatches
			}
			return nil
		})
		if !ok {
			return
		}
	}
	body := service.FreeBusyCalendar(busy, rng, s.now(), rand.Text())
	w.Header().Set("Content-Type", objectType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
