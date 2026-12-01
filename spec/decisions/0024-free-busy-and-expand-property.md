# 0024 — CalDAV `free-busy-query` and `expand-property`

- **Date**: 2026-12-01
- **Decided by**: author (implement the two remaining reports RFC 4791 requires, to the RFC, in their own pull request), the rest the agent's calls
- **Status**: accepted; built 2026-12-01 (issue #111); amends SPEC §9 (surface, privileges, limits), E08's MUST 5, SHOULD privileges and AVOID rows, and decision 0023's "Not built"

RFC 4791 requires two reports pcb refused with 403 `supported-report`: `free-busy-query` (§7.10) and RFC 3253's `expand-property` (§3.8, required by §7.1). Thunderbird sends neither: it asks free-busy of a scheduling outbox, which pcb does not offer (E08 §7). pcb now answers both.

- **free-busy-query (§7.10).** On a calendar: 200 `text/calendar`, one VFREEBUSY (UID, DTSTAMP, the range's bounds as DTSTART and DTEND, an open bound left out) with a FREEBUSY per busy period in the request's `time-range`, in UTC, coalesced per type. §7.10's table: an instance whose TRANSP is TRANSPARENT or whose STATUS is CANCELLED is free, TENTATIVE is `BUSY-TENTATIVE`, any other status `BUSY`; each instance read with its own component's properties (an override's own). An instance without length holds no busy time. Recurrences are expanded as `calendar-query`'s time ranges are (`ical.Expand`, Proton's rule set).
- **Depth.** None is 0 (§7.10): the collection, no calendar object, so a VFREEBUSY with no busy time and no object read; 1 and infinity read its objects. On an object the report is 403 `supported-report` (§7.10's 403); on another collection, too (§7.2 makes ordinary collections optional).
- **Zone.** Floating and all-day times in UTC: the report carries no timezone and pcb has no `calendar-timezone` property, so §7.3 leaves the zone to the server, as for `calendar-query` without one.
- **Refusals.** The body must hold exactly one `time-range` with a valid range, else 400 (§7.10 names no precondition). Past 1 000 instances of one event in the range, or 100 000 busy periods before coalescing, 507 `number-of-matches-within-limits`, the report's postcondition: an open range over an endless series is 507.
- **Privilege.** `current-user-privilege-set` lists `C:read-free-busy` with `D:read`, which aggregates it (§6.1.1; RFC 3744 §5.4 lists contained privileges). Thunderbird reads only `DAV:` privileges (E08 §5), so its read-only decision is unchanged.
- **expand-property (RFC 3253 §3.8).** On every resource: the properties each `DAV:property` names (namespace `DAV:` by default), and every href of a property with nested `DAV:property` elements replaced by a `DAV:response` with those properties of the resource it names, recursively. pcb's href properties name the principal and the calendar home (the root's `current-user-principal`: the account's own principal, on the compatibility URLs too), and expand to them. Depth as PROPFIND: none or 0 the target, 1 its members, infinity 403 `propfind-finite-depth`. At most 64 `DAV:property` elements in all, a name that is not an XML name or over 256 bytes, 400.
- **Advertised.** `supported-report-set` lists `free-busy-query` and `expand-property` on calendars, `expand-property` on objects, the root, the principal and the home (out of allprop there).

Why:
- Both are REQUIRED by RFC 4791 (§7.10, §7.1); clients beyond Thunderbird (Apple's, DAVx⁵-style discovery, scheduling assistants) use them.
- The busy rule lives in `internal/ical` (`Busy`, `Coalesce`, `FreeBusyCalendar`) beside `Match` and `Shape`, named in `internal/service`; the adapter keeps importing the service only. `expand-property` reuses PROPFIND's resources (`each`), so one place says what a resource holds.

Deviations, chosen:
- An object whose times pcb cannot read (it does not parse, a TZID Go does not know, a recurrence outside Proton's set) adds no busy time: its times are unknown, and marking the whole range busy would make the answer useless. Proton's data rarely reaches it (decision 0023).
- The busy rule is §7.10's, not the MCP `free_busy` tool's: an event the account declined but still holds is busy here, as RFC 4791 has no notion of the reader's own participation status. The MCP tool keeps its rule (SPEC §12).

Consequences and limits:
- A VFREEBUSY component stored in a calendar would count too (§7.10); pcb stores only VEVENTs, so none does.
- pcb offers no scheduling (RFC 6638): a client asking another user's free-busy through an outbox gets nothing, as before.
- Cost if wrong: `internal/ical/freebusy.go`, `internal/caldav/freebusy.go` and `expand.go`, the `each` and `eachObject` refactors; removing them means listing two reports again.
