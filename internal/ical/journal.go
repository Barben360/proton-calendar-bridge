package ical

import (
	"slices"
	"strings"
)

// Bytes is in as one VCALENDAR for ParseJournalled to read back, in pcb's own
// journal: the master then its exceptions, each with its alarms and its guests'
// X-PM-TOKEN. Notes and Unwritable are left out. It is served to nobody
// (Object).
func (in Incoming) Bytes() []byte {
	cal := Component{Name: "VCALENDAR"}
	cal.add(Property{Name: "VERSION", Value: "2.0"})
	cal.add(Property{Name: "PRODID", Value: prodID})
	add := func(we WriteEvent) {
		ev := we.Comp.Clone()
		for _, a := range we.Alarms {
			ev.Items = append(ev.Items, Item{Comp: new(a.Clone())})
		}
		cal.Items = append(cal.Items, Item{Comp: &ev})
	}
	if in.Master != nil {
		add(*in.Master)
	}
	rids := make([]int64, 0, len(in.Exceptions))
	for rid := range in.Exceptions {
		rids = append(rids, rid)
	}
	slices.Sort(rids)
	for _, rid := range rids {
		add(in.Exceptions[rid])
	}
	return cal.Bytes()
}

// ParseJournalled reads what Incoming.Bytes wrote: ParseWrite, but the guests
// keep their X-PM-TOKEN, which pcb put there itself. Never for a client's body.
func ParseJournalled(body []byte) (Incoming, error) {
	return parseWrite(body, &deferral{tokens: true})
}

// ScheduleStatus sets SCHEDULE-STATUS=status (RFC 6638 §3.2.9) on the
// ATTENDEE lines of ev whose address, without its scheme, is one of is's. Like
// ScheduleAgentClient it is a render-time marker, never stored.
func ScheduleStatus(ev *Component, status string, is func(address string) bool) {
	for i, it := range ev.Items {
		if it.Comp != nil || !strings.EqualFold(it.Prop.Name, "ATTENDEE") {
			continue
		}
		address := strings.TrimSpace(it.Prop.Value)
		if len(address) >= 7 && strings.EqualFold(address[:7], "mailto:") {
			address = strings.TrimSpace(address[7:])
		}
		if is(address) {
			ev.Items[i].Prop = it.Prop.WithParam("SCHEDULE-STATUS", status)
		}
	}
}
