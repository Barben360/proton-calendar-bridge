# Property mapping: CalDAV PUT → Proton event rows (M4)

What the bridge does with each part of a PUT body, as built in M4. SPEC §8.4 points here. Code:
- `internal/ical/validate.go` (`ParseWrite`: refusals and normalisation);
- `internal/ical/write.go` (`Route`, `Patch`: routing into card parts);
- `internal/ical/alarms_write.go` (VALARM → `Notifications`);
- `internal/service/writeplan.go` (`Plan`: rows, row fields, SEQUENCE, attendees, group refusals);
- `internal/service/write.go` (the executor: refresh, precondition, one Sync call, read-back).

The routing table comes from research B.1 (four independent bridges agree; proton-cal live). Every other rule cites its ruling (M4-R#, `.superpowers/sdd/2026-11-11-m4-caldav-write/progress.md`). Proton's own behaviour on these writes is **not yet observed live**: see E10, E12, E13, E14 and the M4 live session (`HUMAN-CHECKS.md` §6).

Legend:

| Outcome | Meaning |
|---|---|
| **routed** | written into the named card part(s) |
| **transformed** | rewritten before routing (same meaning, Proton's form) |
| **stripped** | dropped; the PUT goes on (accepted and normalised; noted in a debug log line `write normalised`, which `pcb serve`'s default log level does not print) |
| **refused** | 403 `<pcb:CODE xmlns:pcb="urn:pcb"/>` with a short `pcb:reason` of the bridge's own; nothing is sent to Proton |

Part names: **SS** shared signed (clear text, detached signature), **SE** shared encrypted, **CS** calendar signed, **CE** calendar encrypted, **AT** attendees (encrypted under the shared session key). Every part is signed by the primary key of our member's address, in binary mode (`cards.Seal`).

## 1. The request

| Item | Outcome |
|---|---|
| `Content-Type` other than `text/calendar` (parameters ignored) | 415 |
| Body over 8 MiB | 413 |
| Not valid UTF-8, not iCalendar, or not exactly one top-level VCALENDAR | refused `pcb:bad-data` |
| Resource name: empty, `.`, `..`, a `/`, a control character, invalid UTF-8; or over 255 bytes when it is about to become an alias | refused `pcb:bad-resource-name` |
| Resource name that is another UID's alternative name (`~~<base64url>.ics`, M4-R38) | refused `pcb:bad-resource-name` |
| `If-None-Match` naming ETags | evaluated (weak comparison; a missing object passes); an empty list is 412 |
| `If-Match` | `*`: the object must exist; else a comma-separated list (several headers are one list), one of which must be the object's ETag by strong comparison: a weak `W/"…"` tag never matches (RFC 9110 §13.1.1); otherwise 412; a present but blank `If-Match` (empty, spaces or commas only) is 412 too, never an unconditional write |

## 2. VCALENDAR level

| Item | Outcome |
|---|---|
| `VERSION`, `PRODID`, `CALSCALE`, `METHOD`, any other VCALENDAR property (`X-WR-CALNAME`…) | stripped: never read, never routed |
| `VTIMEZONE` | stripped: a TZID is resolved by name with Go's zone database (embedded `time/tzdata`) |
| `VTODO`, `VJOURNAL`, `VFREEBUSY` or any other component | refused `pcb:bad-data` |
| No VEVENT | refused `pcb:bad-data` |
| More than 100 VEVENTs | refused `pcb:too-many-events` |
| VEVENTs of more than one UID | refused `pcb:not-one-uid` |
| A VEVENT without exactly one non-empty UID | refused `pcb:bad-data` |
| Two VEVENTs without RECURRENCE-ID, or two with the same one | refused `pcb:bad-data` |
| A RECURRENCE-ID of another value type (DATE vs DATE-TIME) than the master's DTSTART | refused `pcb:bad-data` |
| A VEVENT with `X-MOZ-FAKED-MASTER:1` (Thunderbird's stand-in master for an orphan exception, E08 §6.4) | stripped, whole VEVENT (M4-R11); the rest is written as exceptions only |

## 3. VEVENT properties

Single-valued properties (`UID`, `DTSTAMP`, `DTSTART`, `DTEND`, `DURATION`, `RRULE`, `RECURRENCE-ID`, `SEQUENCE`, `SUMMARY`, `DESCRIPTION`, `LOCATION`, `STATUS`, `CLASS`, `TRANSP`, `ORGANIZER`, `URL`, `CREATED`, `LAST-MODIFIED`, `GEO`, `PRIORITY`, `COLOR`) given twice in one VEVENT: refused `pcb:bad-data`. A property name outside the RFC 5545 name characters, or a control character other than HTAB in a parameter or value: refused `pcb:bad-data`.

| Property | Outcome | Part(s) | Notes |
|---|---|---|---|
| `UID` | routed | every part | required; the object's identity |
| `DTSTAMP` | routed | every part | absent → the write time, UTC (M4-R8) |
| `DTSTART` | routed | SS | required (`pcb:bad-data` without); floating date-time → `pcb:floating-time`; a TZID Go cannot resolve → `pcb:unknown-tzid`; `/mozilla.org/<date>/<Area/City>` → `Area/City` (transformed); a DATE with a TZID, a UTC time with a TZID, `VALUE` other than DATE or DATE-TIME, malformed → `pcb:bad-data` |
| `DTEND` | routed | SS | same time checks; of DTSTART's value type and not before it, else `pcb:bad-data`; absent (and no DURATION) → all-day: the next day, timed: DTSTART itself (M4-R8) |
| `DURATION` | transformed | → `DTEND`, SS | the DTEND it means, written in DTSTART's form (weeks and days nominal, on the local calendar; hours, minutes, seconds exact); negative, malformed, or hours on an all-day event → `pcb:bad-data`; with a DTEND → `pcb:bad-data` |
| `RECURRENCE-ID` | routed | SS | marks an exception row; `RANGE=…` (this and future) → `pcb:recurrence-range` |
| `RRULE` | routed (maybe transformed) | SS | the supported set in §4; an exception with an RRULE → `pcb:unsupported-recurrence` |
| `EXDATE` | routed | SS **and** CS | every value checked like DTSTART; on an exception → `pcb:unsupported-recurrence` |
| `RDATE` | refused | | `pcb:rdate`: no Proton equivalent |
| `EXRULE` | refused | | `pcb:exrule`: no Proton equivalent |
| `SEQUENCE` | routed (maybe transformed) | SS | 1 to 9 digits, else `pcb:bad-data`; written bare (`SEQUENCE:n`, a parameter is a Proton 500, research A.4); value rules in §6 |
| `ORGANIZER` | routed | SS | a new exception of a series with attendees takes the master's line; another address there → `pcb:attendee-change` (§7); with invites on, a meeting's is the calendar's address, with its display name, once something guests know changes; until then the stored line stays (§7) |
| `X-PM-CONFERENCE-ID` | routed | SS | M4-R6 |
| `STATUS` | routed | CS | `STATUS:TENTATIVE` stripped (Proton refuses it with 2000, research A.4); CONFIRMED and CANCELLED kept |
| `TRANSP` | routed | CS | |
| `COMMENT` | routed | CE | needs the row's calendar session key on update: a row created without a CE part (no `CalendarKeyPacket`) refuses a first COMMENT with `pcb:unsupported-change` (M4-R13) |
| `ATTENDEE` | routed | AT | `X-PM-TOKEN` stripped from the incoming line; the stored line (with its token) is kept; adding or removing an attendee → `pcb:attendee-change`; parameter edits (ROLE, CN, PARTSTAT, RSVP) ignored, stored line kept (M4-R9), but for the account's own PARTSTAT on an invitation while its answers switch is on (§8); any attendee on a new event → `pcb:attendee-change`; rules for new exceptions in §7. With invites on, attendees are added and removed (§7) |
| `SUMMARY`, `DESCRIPTION`, `LOCATION`, `CREATED`, `LAST-MODIFIED`, `CLASS`, `URL`, `GEO`, `PRIORITY`, `CATEGORIES`, `ATTACH`, `CONTACT`, `RESOURCES`, `RELATED-TO`, `REQUEST-STATUS` | routed | SE | the "rest" rule: every VEVENT property not named elsewhere in this table goes to SE (research B.1, F) |
| `X-MOZ-*` at VEVENT level (`X-MOZ-GENERATION`, `X-MOZ-LASTACK`, `X-MOZ-SNOOZE-TIME*`, `X-MOZ-SEND-INVITATIONS`…) | routed | SE | kept byte for byte on later pcb edits; whether the Proton web app keeps them after its own edit: E13 |
| any other `X-` property, any unknown IANA property | routed | SE | as above |
| `COLOR` | stripped | | the client's colour is ignored: a new event sends the row `Color` null, a new exception its master's, an update re-sends the row's (§5); a `COLOR` line already stored in a part (another client's) is kept as it is (M4-R7) |
| `X-PCB-INTEGRITY`, `X-PCB-PLACEHOLDER`, any `X-PCB-*` | stripped | | pcb's own markers; also removed from stored parts when they are patched (M4-R7). A placeholder is refused by service state, never by this property (§8) |
| `X-PM-SESSION-KEY` | stripped | | Proton key material; also removed from stored parts |
| `VERSION`, `PRODID`, `CALSCALE`, `METHOD` inside a VEVENT | stripped | | |
| `VALARM` | transformed | → row `Notifications` | never in a part: §5 |
| any other nested component in a VEVENT | refused | | `pcb:bad-data` |

The served object afterwards is what Proton stored, merged again (Thunderbird re-reads it at once, E08 §4.1). So a client sees: VALARMs regenerated from `Notifications`, `DURATION` as `DTEND`, rewritten RRULEs, no `STATUS:TENTATIVE`, no VTIMEZONE, `COLOR` from the row, `PARTSTAT` from the row's attendee statuses.

## 4. RRULE (rulings M4-R5, M4-R10, M4-R12; research E.1)

Accepted, per FREQ (anything else → `pcb:unsupported-recurrence`; a malformed rule, a part given twice, no FREQ, INTERVAL or COUNT not a positive number, an UNTIL that is neither a DATE nor a UTC date-time → `pcb:bad-data`):

| FREQ | Parts allowed besides FREQ, INTERVAL, COUNT or UNTIL, WKST (a weekday) | INTERVAL at most |
|---|---|---|
| DAILY | none | 999 |
| WEEKLY | `BYDAY` of plain weekdays (`MO,WE`) | 4999 |
| MONTHLY | none; or one `BYMONTHDAY` (1 to 31, -31 to -1); or one plain `BYDAY` weekday with one `BYSETPOS` in {-1, 1, 2, 3, 4} | no bound |
| YEARLY | none; or one `BYMONTH` (1 to 12) with one `BYMONTHDAY` | 99 |

Every FREQ: `COUNT` at most 49; `UNTIL` on or before 2037-12-31 (the date in DTSTART's zone); not both COUNT and UNTIL. HOURLY, MINUTELY, SECONDLY: refused.

A write must not introduce a master DTSTART that is not an occurrence of its rule: one whose calendar day (in its TZID's zone; a UTC `Z` time on its UTC day; a DATE as written) does not match the rule's `BYDAY`, `BYMONTHDAY`, `BYDAY` + `BYSETPOS` or `BYMONTH` + `BYMONTHDAY` (INTERVAL does not matter: DTSTART sets the phase). Refused, `pcb:unsupported-recurrence` with reason `DTSTART is not an occurrence of the RRULE`, before any write: a create of such a master, and an update whose master DTSTART or RRULE differs from the stored row's (the same instant, DATE or not and zone; the RRULE compared as normalised, parts in any order). An update that keeps both passes even when the stored series is off its rule (a re-PUT after an alarm is dismissed, a title edit). The comparison is conservative: the same instant re-sent in another zone notation (`Z` for a stored `TZID=UTC`, an alias such as `Asia/Calcutta` for `Asia/Kolkata`, or another zone of the same offset) counts as a change, so such an update of an off-rule stored series is refused; a client re-sending the zone it was served is not affected [assumed: Thunderbird keeps the TZID of an event it did not move]. Why: Proton drops such a DTSTART and counts COUNT from the first match while Thunderbird shows it [verified: live 2026-11-13, `spec/HUMAN-CHECKS.md` W8]. The rule is checked after the rewrites below, which keep its meaning; a rule without a BY part always holds its DTSTART; exceptions carry no rule; reads are not checked [verified: `TestRRuleStartMustBeAnOccurrence`, `TestSameRecurrence`, `TestAStoredDTSTARTOffItsRuleIsEditedUnlessTheWriteMovesIt`, `TestAnExceptionMovedOffTheRuleIsPlanned`].

Transformed (same meaning, Proton's form):

| Client form | Written | Ruling |
|---|---|---|
| `FREQ=MONTHLY;BYDAY=<n><DAY>`, n in 1..4 or -1 (`+n` allowed), one day, no BYSETPOS | `FREQ=MONTHLY;BYDAY=<DAY>;BYSETPOS=<n>` (other ordinals: refused) | M4-R5 |
| `FREQ=DAILY;BYDAY=<plain days>` with INTERVAL absent or 1 (Thunderbird's "every weekday" [inferred]) | `FREQ=WEEKLY;BYDAY=<same days>`; DAILY BYDAY with INTERVAL above 1: refused | M4-R12 |

Not checked by the bridge: that DTSTART is the rule's first occurrence (research E.1 says the web client requires it; E12 live step). Known gaps (final audit): `INTERVAL=01` and duplicate days in a DAILY BYDAY are rewritten as sent.

## 5. VALARM → `Notifications`, and the other row fields

Proton keeps reminders in the row's plaintext `Notifications` (`[{Type, Trigger}]`), never in a card part (research D). Rules ported, as rules, from cal-gateway (README credits), except for email.

Email notifications (`Type` 0) are Proton-side (Fix 4, the author's choice A): Proton's servers send them and a CalDAV client cannot act on them. pcb does not serve them as VALARMs, from a row's list or from the calendar defaults a `null` row follows, and never writes one from CalDAV; an update keeps the row's. One exception to "not served": a row without a `Notifications` field (older clients kept alarms in the card) is served with its card's VALARMs as stored, an `ACTION:EMAIL` one included; a write ignores that EMAIL alarm on both sides of the comparison, so it changes nothing. Why: a new Proton calendar's defaults are an email and a device notification; pcb served both, Thunderbird's edit dialog showed one reminder and saved the DISPLAY one alone, and the update turned the row's `null` into that one entry, losing the email reminder [verified: live 2026-11-13, `HUMAN-CHECKS.md` 6.3 D4; `TestThunderbirdKeepsProtonEmailReminders`, `TestEmailNotificationsStayProtonSide`].

| VALARM | Outcome |
|---|---|
| `ACTION:EMAIL` | dropped (email notifications are Proton-side) |
| `ACTION:DISPLAY` or `AUDIO` | `Type` 1 |
| other ACTION, no or several ACTION or TRIGGER | dropped |
| TRIGGER `VALUE=DATE-TIME` (absolute) or `RELATED=END` | dropped |
| TRIGGER after the start | dropped, except on an all-day event less than 24 h after its start (that day at that time) |
| TRIGGER relative to the start, before it or at it | kept: seconds cut, written on one unit (W, D, H or M, the largest that divides it) for a timed event, as days plus a time of day for an all-day one |
| a unit over Proton's bound (weeks 999, days 6999, hours 999, minutes 9999) | dropped |
| more than 10 kept | the first 10 kept, the rest dropped |
| `DESCRIPTION`, `SUMMARY`, `REPEAT`, `DURATION`, `ATTACH`, `X-MOZ-LASTACK` and every other VALARM-level property | lost: Proton has nowhere to keep them (research F). The VEVENT-level `X-MOZ-LASTACK` and `X-MOZ-SNOOZE-TIME*` survive in SE; whether Thunderbird needs the VALARM-level one is a live check (`HUMAN-CHECKS.md` §6) |

Dropping an alarm never refuses the PUT. The tri-state, compared by meaning (type and signed offset, any order or spelling: `-P1D` is `-PT24H`); "the set" is the client's device notifications:

| Case | `Notifications` sent |
|---|---|
| create, no VALARM | `[]`, or `null` when the calendar's default set is empty too |
| create, the set equals the calendar's whole default set (part-day or full-day) | `null` (follows later changes of the defaults); never when the defaults hold an email notification |
| create, otherwise | the array |
| create of a new exception of a stored master (Thunderbird moving one occurrence) | as an update against the master's set: the master's value when the set equals its device part (`null` stays `null`), else the set then the master's email entries (a `null` master's: the defaults'), so the occurrence keeps the series' email reminder [verified: `TestEmailNotificationsStayProtonSide`] |
| update, the set equals the device part of the one pcb served from (the defaults when the row has `null`, the row's list, the parts' VALARMs when the row has none) | the row's own value, unchanged (`null` stays `null`) |
| update, otherwise | the set, then the email entries of that one unchanged (a `null` row's: the defaults'), within 10 |
| update of a row stored without the field (never seen live: every cached row has `null` or a list) | as above, but "the row's own value" is the parts' VALARMs as a list (`[]` when none): pcb never sends `Notifications` absent, because Proton turns it into `null` on an update, the calendar's defaults, not the row's own [verified: live 2026-11-13, L.4 #10, `TestUpdateOfARowServedWithoutNotificationsKeepsItsReminders`] |

Other row fields:

| Field | Create | Update | Notes |
|---|---|---|---|
| `Color` | `null`; a new exception: its master's | the row's (`null` when it has none: Proton keeps the stored colour) | client `COLOR` ignored |
| `Attendees` (`Token`, `Status`, `Comment`) | `[]`; a new exception: its master's | the row's, as received | an omitted list wipes RSVPs (research A.2) |
| `IsOrganizer` | absent; a new exception: its master's | the row's (absent when absent or null) | |
| `Permissions` | 1 | 1 | what every bridge sends (research A.2) |
| `SharedKeyPacket`, `CalendarKeyPacket` | minted AES-256 keys, each wrapped to the primary calendar key only | never sent: the row's session keys are reused | §8, SPEC §5.3 |
| `PersonalEventContent` | not sent | not sent | personal parts are never written (M4-R29); an update of a row that holds one is refused, `pcb:personal-part` (§8), until live check L.4 #10 shows what Proton does to a part left out |
| Plaintext times, `RRule`, `Exdates`, `RecurrenceID`, `IsImport` | not sent | not sent | Proton derives the columns from SS (research C) |

## 6. SEQUENCE (ruling M4-R4)

- The value written is max(incoming, stored).
- It becomes stored + 1 when the shared signed content changes (DTSTART, DTEND, RRULE, EXDATE or RECURRENCE-ID, compared by meaning: instants and zones, EXDATE as a set, RRULE parts in any order, `INTERVAL=1` as absent) and the client did not bump it.
- No bump on text-only or alarm-only edits.
- With invites on, a meeting's rows follow the emails instead: SPEC §9 (Meetings with guests) says which number each email and each row gets. An `EXDATE` alone raises that date's number, not the series' row's.
- An exception's SEQUENCE is at least its master's (Proton refuses less with 2001, research A.4).
- Every master pcb writes carries a SEQUENCE: the value above, `0` when neither the client nor the stored row has one. Why: Proton refuses (2001) an exception of a master whose shared signed part has no SEQUENCE, whatever the exception's; Thunderbird creates series without one [verified: live 2026-11-13, `HUMAN-CHECKS.md` 6.3 D7; `TestAMovedOccurrenceOfASeriesWithoutSequenceIsWritten`, `TestEveryWrittenMasterCarriesASequence`]. A master stored without one (another client's) gets `SEQUENCE:0` when it is written anyway, and with any write to its series (an exception created, updated or deleted), first in the same call, its body otherwise unchanged; an unchanged body still sends nothing [verified: `TestASeriesWriteGivesAMasterWithoutSequenceItsSequence`, `TestAnExceptionEditUnderAMasterWithoutSequenceIsWritten`; Proton's refusal of an exception update or delete under such a master is assumed from the create's, not seen live]. The fake refuses an exception create and an exception update under such a master (2001); the update's refusal is [assumed, not measured live]. A client re-sending the master without its served `SEQUENCE:0` changes nothing (the stored value is kept). An exception keeps the rules above (written when the client or the row has one, or when its master's is above 0): Proton takes an exception without SEQUENCE once its master has one [assumed: the live bisection sent exceptions with `SEQUENCE:0` only; the next live D7 check measures it].
- If Proton drops an unbumped text edit (research A.4 [conflict]), the read-back does not show it and the PUT answers 503, never 2xx (`TestDroppedEditIsNeverASuccess`); live check in `HUMAN-CHECKS.md` §6.

## 7. Series and attendees (rulings M4-R9, M4-R27, M4-R28, M4-R29)

| Body | Rows written (one Sync call, master first) |
|---|---|
| new UID | create the master, then one create per exception VEVENT; a body with exceptions only → `pcb:unsupported-change` |
| master + exceptions, rows exist | update the master; update each exception row the body still has; create a new exception row; delete each exception row the body no longer has (PUT replaces the whole resource) |
| delete one occurrence | the master's new EXDATE (update) and, when that occurrence had an exception row, its delete |
| exceptions only, and the UID has no master row | update or delete those exception rows; never create a master or a new exception (`pcb:unsupported-change`) |
| exceptions only, and the master row exists | `pcb:unsupported-change` (the body leaves out the master) |
| DELETE of the object | every row of the UID |

A row whose parts and notifications do not change gets no operation; a body that changes nothing sends no call and answers 204.

Attendees: adding or removing one (compared by address, case-folded) is `pcb:attendee-change`. A new exception must carry its master's attendee set (Thunderbird copies it): it is written with the master's stored ATTENDEE lines (their `X-PM-TOKEN` included), the master's ORGANIZER line and statuses (live check: Proton accepts tokens reused on another row). Nobody is notified. All this holds with the account's invites switch off, the default, on the compatibility URLs, in a calendar the account does not own, and for agents.

**With invites on** (on the account's own URLs, in a calendar it owns and may write; nothing turns the switch on yet), the account's own meetings are written so. Whom each save tells, and in which order: SPEC §9.

| Line | What pcb writes |
|---|---|
| `ORGANIZER` | the calendar's address, with its display name as `CN`, whatever address of the account the body names; the stored line stays while nothing guests know changes; another person's, on an event with attendees → `pcb:invitation` |
| `ATTENDEE` of the account | under any spelling of its addresses: never added, never emailed; one already stored stays |
| `ATTENDEE` added | `CN` (the address when absent), `ROLE=REQ-PARTICIPANT` unless the body says `OPT-PARTICIPANT`, `RSVP=TRUE`, `X-PM-TOKEN` (the SHA-1 of the UID and of Proton's canonical form of the address), and its `SCHEDULE-AGENT` when it is `CLIENT` or `NONE`. Two spellings of one address are one guest. One without an email address → `pcb:attendee-change` |
| `ATTENDEE` kept | the stored line, as with the switch off |
| `ATTENDEE` removed | the line goes from the row, and from every occurrence that has the series' guests |
| on a changed occurrence | the series' guests, all of them: a guest more or less on one occurrence → `pcb:attendee-change`. One whose guests already differ in Proton is left as it is while nobody is told of it |
| `PARTSTAT` | the row's own statuses, never the body's. A new time or rule puts them back to `NEEDS-ACTION`; a new occurrence row starts so when it moves, else with the series' |
| `EXDATE` | the date's cancellation. The row's exception, if any, is deleted with it; an exception row the save does not name (made in Proton meanwhile) stays |
| `SCHEDULE-AGENT` | `CLIENT` or `NONE` on a guest the app adds is stored and served back, and pcb never emails that guest. pcb no longer adds `CLIENT` when it serves the meeting |
| `SCHEDULE-STATUS` | `5.1` served on a guest who stays and was not told; never stored, never read as a change |

[verified offline: `TestPlanInviteOrganizer`, `TestPlanInviteFiltersOwnAndDuplicates`, `TestPlanInviteRole`, `TestPlanInviteScheduleAgent`, `TestInviteGuestsOfASeries`, `TestPlanInviteDateOfOtherGuests`, `TestPlanInviteSeriesRefused`, `TestInviteKeepsADateMadeMeanwhile`, `TestNotToldGuestIsServed`]

An update of the row also carries, as Proton's web app sends them, `AddedProtonAttendees` (the event's key, encrypted to each added guest who has a Proton account: Proton took it from pcb, `spec/experiments/E24-organizer-live.md`), `RemovedAttendeeAddresses` (the guests removed) and `CancelledOccurrenceContent` (the signed part of the one occurrence cancelled, when a guest has a Proton account). The last two were read from source and never sent to the real Proton.

Answering an invitation (§8, invitations design §6.3) is a series answer only: the master's PARTSTAT for the account is the answer; each exception row that carries the answering address's attendee has its status reset with it. An exception may come back with its row's status or, for the address that answers, with the series' new answer. An exception row whose PARTSTAT changes to anything else (the series' old answer and another address's included), or a new exception that is its occurrence but for PARTSTAT (at its `RECURRENCE-ID`, an occurrence of the rule, same length, the master's other lines), is one occurrence answered: `pcb:invitation-occurrence`, reason `answering one occurrence is not supported yet: answer the whole series`. Any other new exception of an invitation is `pcb:invitation`, as in phase 1.

## 8. Refusals that come from the stored event, not the body

The executor reads the UID's rows from Proton (`ListByUID`) before planning. Then:

| Code | When | Ruling |
|---|---|---|
| `pcb:placeholder` | a row renders as a placeholder (does not decrypt or parse, the calendar's keys failed, its Notifications do not read) | M3-R4 |
| `pcb:undecryptable` | a part of a row does not decrypt | |
| `pcb:not-ours` | a part is authored by an address that is neither ours nor trusted (a member of a shared calendar the account has not trusted, `pcb trust add`) | M4-R18, trusted-members design §6 |
| `pcb:unverified` | a part of ours or of a trusted member's is unsigned or its signature does not verify (any kind, attendees and personal included); a part signed by Proton's Android app that verifies only without the spaces and tabs at line ends (`LegacyVerified`, SPEC §5.3) is not refused | M4-R18, R19, trusted-members design §6 |
| `pcb:invitation` | the event is someone else's invitation (below) and the PUT changes more than its alarms (and, answers on, the account's own PARTSTAT), reason `only the alarms of an invitation can change`; an answer other than accepted, tentative or declined, reason `an invitation can only be accepted, declined or answered maybe`; an answer for an account pcb cannot find on the row, reason `pcb cannot find the account among this invitation's attendees`; an answer from an address whose key is not unlocked, reason `pcb cannot send from the invited address: its key is not unlocked`; two addresses of the account with different answers, reason `the account's addresses on this invitation have different answers: answer with one of them`; an answer to an invitation its organizer cancelled (`STATUS:CANCELLED` on the master; MCP too), reason `the organizer cancelled this event: it cannot be answered` [live, E21 16.4: a REPLY had left]; a DELETE of the whole object is not refused (below) | B.3, M4-R27, invitations design §6.1, §6.3 |
| `pcb:invitation-occurrence` | answers on: an answer to one occurrence of a recurring invitation (§7) | invitations design §6.3 |
| `pcb:untrusted-key` | a row's key packet differs from its pin and the PUT sends parts (an invitation's alarms and answer are exempt, below); or a session key is not proven by a key we hold (ours or a trusted member's, §5.3); or a row's UID column is not the event's UID | M4-R14, R17, R19, R30, trusted-members design §6 |
| `pcb:unsupported-change` | the change needs a session key the row lacks; two exception rows for one occurrence; two parts of one kind in a row; series cases of §7 | M4-R13, R15 |
| `pcb:personal-part` | a row holds a personal part (per-user data, such as alarms stored before they moved to `Notifications`): an update never re-sends it (§5), and what Proton does to a part left out is live check L.4 #10; reason `this event has per-user data pcb cannot rewrite yet`. Lifted once L.4 #10 passes | M4-R29, audit write-I3 |
| `pcb:misrouted-stored-line` | a stored signed part holds a property that belongs in an encrypted part (we would sign it in clear) | M4-R16, R19 |
| `pcb:proton-refused` | Proton refused the call or one entry, and the read-back shows no concurrent change by someone else and not every operation done; other entries of the same call may have landed, so Proton can hold part of the change (a half-applied series edit is answered 403 and the client's next read shows it); the reason gives Proton's code only (audit write-M3; SPEC §8.1 step 9) | M4-R34 |

With invites on, a save that emails guests has refusals of its own. 403: `pcb:guest-unreachable`, `pcb:too-many-guests`, `pcb:invites-move`, `pcb:invites-address`, `pcb:attendee-change` (§7), and `pcb:invitation` for another person's `ORGANIZER`. Not refusals of the change but of the moment: 502 `pcb:invitation-not-sent`, 504 `pcb:invitation-outcome-unknown`, 503 `pcb:invitation-in-flight`, 429 `pcb:too-many-invitations`. When each comes: SPEC §9 (Meetings with guests).

A DELETE skips the trust checks (placeholder, undecryptable, not ours, unverified, untrusted key) and `pcb:personal-part`: it re-signs nothing and leaves no part behind, so an event one cannot read or rewrite can still be deleted (M4-R27). Only the write gate refuses it. Someone else's invitation still to come and not declined is declined first when the request came on the account's own URL without `Schedule-Reply: F`, the answers switch is on and the account can answer it: the REPLY and its status (Answers, below), then the DELETE, in one request (decision 0028). An answer that fails is the answer's refusal and the rows stay.

**Invitations** (`spec/designs/2026-12-09-invitations-design.md` §6.1). An event is someone else's invitation when a row of it opens, its ORGANIZER is set and is not one of the account's addresses (an alias is the account's; `mailto:` and case do not count; an event without ORGANIZER is not one), and it has at least one ATTENDEE; or when a row carries an `AddressKeyPacket` (auto-added, research B.3). An external organizer's rows never carry one: the ATTENDEE rule is what catches them [verified: live 2026-12-09, `spec/experiments/E20-invitations-live.md` 15.1]. That holds whatever its key packets: an invitation answered in Proton's web app (an upgraded row, no `AddressKeyPacket` left) is one too. A foreign ORGANIZER without any ATTENDEE is not one: an `.ics` imported from a ticketing or booking site (`ORGANIZER:mailto:noreply@…`, no attendee) stays the account's own event, edited and deleted as before. The writes and the MCP view (`docs/agents.md`) apply this one rule (`invitedBy`, `internal/service/writeplan.go`). The account's addresses here are those whose keys unlock plus the address it logged in with; that set can differ from the principal's `calendar-user-address-set` (design §6.1, `service.Local.Addresses`), which lists the enabled addresses only. A row that does not open is told by its `AddressKeyPacket` alone, so a DELETE of an upgraded invitation that does not open is not refused. Only its alarms change, as in Proton's apps:
- The body is parsed leniently (`ical.ParseLenient`): the refusals of Proton's recurrence write subset (§4: an RRULE outside it, `RDATE`, `EXRULE`) are deferred, since an invitation's recurrence is only compared, never written; the plan of any other event refuses with them, and a body outside that subset that cannot be an invitation (its ORGANIZER absent or the account's, or a foreign ORGANIZER with no ATTENDEE) is refused before any call, as before.
- The body must hold the event's rows (the master when it has one, the same exceptions; no row added or dropped), each meaning its row. So a reminder set on one occurrence of a recurring invitation is refused (`pcb:invitation`): the client sends it as a new exception, a row the event does not have; a reminder on the whole series, or on an occurrence that already has its own row, is written. The stored event holds the organizer's own iCalendar, so it is normalised as a body is (`ical.Normalised`: `DURATION` made `DTEND`, `STATUS:TENTATIVE` dropped, an ordinal MONTHLY `BYDAY` with `BYSETPOS`). `DTSTART`, `DTEND`/`DURATION`, `RRULE`, `EXDATE` and `RECURRENCE-ID` compare by meaning (§6's rule: instants and zones, RRULE parts in any order, `INTERVAL=1` as absent, EXDATE as a set); every other line through `ical.Patch` on both sides, but for: its VALARMs; `invitationNoise` (`internal/service/writeplan.go`: `DTSTAMP`, `LAST-MODIFIED`, `CREATED` and any `X-MOZ-*` property, which Thunderbird changes or adds on a save (`CREATED`: live, E21 16.5, on a decline); the client's are dropped and the stored ones kept); and the attendees' parameters (Patch knows an ATTENDEE by its address), the account's own `PARTSTAT` included while the account's **answers** switch is off (design §6.2; the answer below otherwise). Anything else, `SEQUENCE` and ORGANIZER included, is `pcb:invitation`.
- **Answers** (phase 2, design §6.3), only while the account's answers switch is on and the PUT came on its per-account URL (`/dav/<local-id>/`; on the compatibility URLs the account's PARTSTAT stays ignored, ruling S4, since Thunderbird then sends its own reply). The account may be invited on several of its addresses: each has its own ATTENDEE line, whose `X-PM-TOKEN` names its attendee on the row (`Token`); the organizer's own attendee entry, which an external organizer's row carries (E20 15.1), is never one. The client's line of every such address is read: a PARTSTAT (absent: `NEEDS-ACTION`) that differs from what pcb served (the row's status for that attendee, §5) is an answer, given from that address, when it is `ACCEPTED`, `TENTATIVE` or `DECLINED`, and `pcb:invitation` otherwise; with no line changed there is none (a re-PUT of the same answer sends nothing, 204). When several lines change they must give the same answer, and the first stored one is taken, the alias an event came through (decision 0027) after the account's own addresses (one REPLY for one PUT); different answers are `pcb:invitation`. A changed line whose token no attendee of the master row holds is `pcb:invitation` (`pcb cannot find the account among this invitation's attendees`); an invitation with no line of the account only has its alarms changed. The addresses read here are the account's (above) and the enabled ones the principal advertises: an answer from one whose key is not unlocked is `pcb:invitation`, since pcb cannot send from it, rather than ignored. `SCHEDULE-AGENT=CLIENT` on the client's line (whether Thunderbird's "do not send a response" sets it is a live check, design §6.3) records the answer without the REPLY email. The alarms the client changed are written beside the answer. The answer carries the row and attendee IDs, the invited address (an alias included), the organizer, the row's previous status, the exception rows to reset, the organizer's `SEQUENCE`, the title, the stored master and its last occurrence's end (none for an endless rule); whether the master row carries an `AddressKeyPacket` (a Proton organizer's auto-added row) decides the `upgrade` step. Occurrence answers: §7.
- Each row whose alarms change gets `PUT /calendar/v1/{cal}/events/{id}/personal` with `{"Notifications": [...], "Color": ...}` (`events.PutPersonal`), `Color` the row's own re-sent unchanged (null only when the row has none, as an update's, §5: what Proton does with null there is not measured), its list computed as an update's (§5: the client's device alarms, then the row's email entries; `[]` for none, never null), never the sync call: no card part is sent, so the organizer's parts are never re-signed or re-encrypted. The body's shape answers 200/1000 and leaves the organizer's parts and key packets as they were [verified: live 2026-12-09, E20 15.7, with `Color` null]. The rows are then read back and stored; the write is confirmed when they hold every list sent (503 otherwise; 403 `pcb:proton-refused` when Proton refused one).
- Proton resets an invitation's notifications when it applies an update from the organizer (measured E20 15.7: an alarm written through `PUT …/personal` on an external organizer's series was gone after the organizer moved it; whether to `[]` or to the calendar's defaults was not recorded). pcb does not restore them: the person sets them again (`docs/thunderbird.md`, `docs/agents.md`); https://github.com/Barben360/proton-calendar-bridge/issues/132 tracks pcb restoring them.
- A body that changes nothing else and no alarm sends nothing (204). Nothing of the ignored lines is stored: Thunderbird's `X-MOZ-LASTACK` is not kept on an invitation (`spec/OPEN.md`).
- `pcb:not-ours`, `pcb:unverified` and `pcb:personal-part` do not apply (nothing is re-signed; `PUT …/personal` is how per-user data is written); `pcb:placeholder`, `pcb:undecryptable` and `pcb:untrusted-key` (a row's UID) still do. A row's key packet that differs from its pin does not refuse an alarm write: `PUT …/personal` sends no card part and encrypts nothing to the row's session key, so a substituted packet learns nothing from it, and Proton itself replaces a Proton organizer's `AddressKeyPacket` with a `SharedKeyPacket` once the account answers the invitation in Proton's web app (E20 15.6, issue #134). Nor does it refuse an answer, which sends no card part either. The pin still refuses any write that sends parts; it moves only with pcb's own upgrade of the row (SPEC §5.3).

UIDs are compared unescaped (RFC 5545 TEXT, audit write-I2): should Proton's UID column hold `a,b` for `UID:a\,b` (the UID-escaping question, SPEC §5.3), a PUT of that object at its own name is the same object, never a 409 naming itself; pcb cannot rewrite it while the two forms differ, so it answers 503 (nothing sent). The same UID at another name is a 409 naming the object's name.

Every refusal (each 403 `pcb:CODE`, 403 `need-privileges`, 409 `no-uid-conflict`, 412) is logged by `pcb serve` at warning level (the same code and href at most once per 10 minutes, then with `repeated=N`): `refused a CalDAV write` with the method, status, code, calendar ID, href and reason (fixed text; a 409 adds the conflicting href), never the body or the event's content (audit write-I1).

Not a pcb precondition: a read-only calendar is `DAV:need-privileges` (403); an undecided write gate is 503 (M4-R39). See SPEC §8.1 and §9 for the whole status mapping.

## 9. How stored lines are kept on update (`ical.Patch`)

- Each card part is patched in place, never rebuilt: an unchanged line keeps its part and its stored bytes (folding included).
- A single-valued property is compared with the copy pcb served (the first stored one, in part order); edited, it is replaced in place in every part that holds it.
- A multi-valued line (`ATTENDEE` by address, `EXDATE`, `CATEGORIES`, X- lines…) is kept where stored when the body still has it, as a multiset; a new one goes where §3 routes it.
- A stored line the body no longer carries is removed from every part, except nested components and `COLOR` lines (another client's data, kept).
- A part whose lines do not change keeps its stored bytes, but it is not re-sent as stored: when any line changed (or the reminders), every part of the update is sealed again (`cards.Seal`: signed with our key and encrypted with the row's session key). An update that changes no line and no reminder sends no call at all (204) (audit write-M1) [source: `Plan.update`, `internal/service/writeplan.go`; the no-call case: `TestAttendeeParameterEditsAreIgnored`].
- Part order and VCALENDAR wrapper are rewritten in Proton's fragment form: `BEGIN:VCALENDAR`, `BEGIN:VEVENT` … `END:VEVENT`, `END:VCALENDAR`, CRLF, folded at 75 octets, no VERSION or PRODID, no final CRLF (research B.4).
