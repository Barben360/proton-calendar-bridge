package service

import (
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
)

// The CalDAV search of RFC 4791 over rendered objects (ical.Match,
// ical.Shape), named here so the CalDAV adapter need not import
// internal/ical: it parses a calendar-query or a report's calendar-data,
// reads objects through API and applies these to them.
type (
	TimeRange   = ical.TimeRange
	CompFilter  = ical.CompFilter
	PropFilter  = ical.PropFilter
	ParamFilter = ical.ParamFilter
	TextMatch   = ical.TextMatch
	DataRequest = ical.DataRequest
	CompSelect  = ical.CompSelect
	PropSelect  = ical.PropSelect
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

// QueryZone is the zone of a calendar-query's timezone element (ical.Zone).
func QueryZone(vtimezone []byte) (*time.Location, error) { return ical.Zone(vtimezone) }
