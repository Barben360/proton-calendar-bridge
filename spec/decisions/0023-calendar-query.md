# 0023 — CalDAV `calendar-query`, to RFC 4791

- **Date**: 2026-12-01
- **Decided by**: author (implement `calendar-query` to the RFC rather than a shortcut that returns every object; keep the code as clean as the rest), the rest the agent's calls, checked by three independent reviews (RFC conformance, iCalendar logic, the CalDAV adapter)
- **Status**: accepted; built 2026-12-01 (issue #109); amends SPEC §6 (recurrence) and §9 (surface, limits) and E08's MUST 5 and AVOID rows

Clients other than Thunderbird search a calendar instead of syncing all of it: Noctalia's CalDAV client fetches events with a `calendar-query` over a time range and asks the server to expand recurrences, and got 403 `supported-report`. pcb now answers `calendar-query` (RFC 4791 §7.8) on calendars and objects, honours the `calendar-data` a report asks for (§9.6) in `calendar-multiget` too, and answers `calendar-multiget` on an object (§7.9).

- **Filters (§9.7, §9.9).** `comp-filter` with `is-not-defined`, `time-range` and nested filters; `prop-filter` with `is-not-defined`, `time-range` (on the properties §9.9 defines it for) and `text-match`; `param-filter`. A VEVENT's time range follows §9.9's table over every instance (`ical.Expand`, Proton's rule set), an override at its own times; a time range on DTSTART or DTEND tests every instance's value, DTEND inferred from DURATION; a VALARM's is its triggers at every instance, repetitions included. Collations `i;ascii-casemap` (the default) and `i;octet`, advertised in `supported-collation-set`.
- **Calendar data (§9.6).** `comp`/`prop`/`allprop`/`allcomp` (with `novalue`), `expand` (one VEVENT per instance in the range, RECURRENCE-ID, no recurrence property, TZID times in UTC, no VTIMEZONE), `limit-recurrence-set` (the master, and the overrides whose current or original time is in the range); `limit-freebusy-set` is accepted and has nothing to act on.
- **Zone (§7.3, §9.8).** Floating and all-day times are read in the request's `timezone`, by that VTIMEZONE's own observances (turned into a Go zone), whatever its TZID names. Without one, in UTC: pcb has no `calendar-timezone` property, and §7.3 then leaves the zone to the server. A VTIMEZONE that is not valid (no observance, no offsets) is 403 `valid-calendar-data`; one whose rules take a form no zone uses (not yearly) is read by the zone its TZID or `X-LIC-LOCATION` names when Go knows it, else refused the same way.
- **Refusals.** Each is the precondition §7.8 names: `valid-filter` (wrong nesting, a `time-range` where §9.9 defines none, a malformed range), `supported-filter` naming the property (a `time-range` on an `X-` property), `supported-collation`, `supported-calendar-data` (not iCalendar 2.0). A malformed `calendar-data` request, or a filter name over 256 bytes, is 400; more than 256 filter elements, 413.
- **Depth.** None is 0 (§7.8): on a calendar, which is no calendar object, nothing matches. 1 and infinity test its objects; on an object, that object.
- **Limits.** No paging, as for the other reports (M3-R23): more matches with `calendar-data` than the listing cap (1 000), an expansion past 1 000 instances of one object, or a reshaped report body over 64 MiB, is 507 `number-of-matches-within-limits`, the report's postcondition.
- **Advertised.** `supported-report-set` lists `calendar-query` on calendars, and `calendar-multiget` and `calendar-query` on objects (out of allprop there).

Why:
- `calendar-query` is REQUIRED by RFC 4791; an answer that ignores the filter would make every client download everything and trust a wrong answer.
- The filter and calendar-data rules are iCalendar semantics: they live in `internal/ical` (`Match`, `Shape`, `Zone`), named in `internal/service` so the adapter keeps importing the service only.

Deviation, chosen: what pcb cannot evaluate on an object (it does not parse, a TZID Go does not know, a recurrence outside Proton's set) passes the test, and an object it cannot expand or limit keeps its whole recurrence set (still cut to the `comp` asked for). RFC 4791 does not allow this: §9.9 says the server MUST only return objects that match. pcb returns more rather than hide an event from a client that cannot know it was hidden; the client filters again. Proton's data rarely reaches these cases: pcb refuses writes outside Proton's rule set, and Proton's TZIDs are IANA names.

Consequences and limits:
- A `time-range` on a VTODO, VJOURNAL or VFREEBUSY is accepted; pcb never stores them, so it never applies.
- A client that sends no Depth gets an empty answer from a calendar, as §7.8 says; Noctalia sends Depth 1.
- Thunderbird does not send `calendar-query`; it picks `sync-collection` from `supported-report-set`, which still lists it, and its multiget body asks for whole objects, served byte for byte as before.
- Not built, as before this decision: `free-busy-query` (§7.10) and `DAV:expand-property` (§7.1), both 403 `supported-report`.
- Cost if wrong: `internal/ical/query.go`, `shape.go` and `vtimezone.go`, `internal/service/query.go`, `internal/caldav/query.go` and the report changes; removing it means listing two reports again.
