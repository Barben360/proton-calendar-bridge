package service

import (
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
)

// The CalDAV search of RFC 4791 over rendered objects (ical.Match,
// ical.Shape, ical.Busy), named here so the CalDAV adapter need not import
// internal/ical: it parses a calendar-query, a free-busy-query or a
// report's calendar-data, reads objects through API and applies these to
// them.
type (
	TimeRange   = ical.TimeRange
	CompFilter  = ical.CompFilter
	PropFilter  = ical.PropFilter
	ParamFilter = ical.ParamFilter
	TextMatch   = ical.TextMatch
	DataRequest = ical.DataRequest
	CompSelect  = ical.CompSelect
	PropSelect  = ical.PropSelect
	BusyPeriod  = ical.Period
)

// ErrTooManyInstances is ShapeObject's answer to an expansion of more
// instances than its cap.
var ErrTooManyInstances = ical.ErrTooManyInstances

// MatchObject reports whether a rendered object matches the calendar-query
// filter f, floating and all-day times read in loc; what it cannot decide
// matches (ical.Match).
func MatchObject(data []byte, f CompFilter, loc *time.Location) bool { return ical.Match(data, f, loc) }

// ShapeObject is a rendered object as a report's calendar-data asks for it
// (ical.Shape): expanded (at most max instances) or limited, then cut.
func ShapeObject(data []byte, d DataRequest, loc *time.Location, max int) ([]byte, error) {
	return ical.Shape(data, d, loc, max)
}

// ObjectBusy lists a rendered object's busy periods in r, each cut to r, by
// RFC 4791 §7.10's table (ical.Busy): ok false when its times cannot be
// read; more than max instances of one event in r is ErrTooManyInstances.
func ObjectBusy(data []byte, r TimeRange, loc *time.Location, max int) ([]BusyPeriod, bool, error) {
	return ical.Busy(data, r, loc, max)
}

// FreeBusyCalendar is a free-busy-query's answer: one VFREEBUSY of busy over
// r (ical.FreeBusyCalendar).
func FreeBusyCalendar(busy []BusyPeriod, r TimeRange, now time.Time, uid string) []byte {
	return ical.FreeBusyCalendar(busy, r, now, uid)
}

// QueryZone is the zone of a calendar-query's timezone element (ical.Zone).
func QueryZone(vtimezone []byte) (*time.Location, error) { return ical.Zone(vtimezone) }
