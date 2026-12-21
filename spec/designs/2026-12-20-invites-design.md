# Inviting guests from calendar apps and agents — design

- **Date**: 2026-12-20
- **Issue**: https://github.com/Barben360/proton-calendar-bridge/issues/125 (epic https://github.com/Barben360/proton-calendar-bridge/issues/115, phase 3)
- **Status**: proposed; reviewed by a builder check 2026-12-21, its questions settled as [call]s (§17)
- **Replaces**: the phase 3 outline of `2026-12-09-invitations-design.md` §8
- **Amends once built**: SPEC §3 (organising meetings leaves "Not planned"), §9 (CalDAV scheduling), §12 (MCP attendees and grants); `spec/mapping.md` §7 and §8; decision 0025 ("Not done"); `docs/security.md`. Recorded as decision 0029.

Marks: **[author]** decided by the author; **[call]** the agent's call, open to correction; **[source]** read in Proton's WebClients (GPL-3.0, read and never copied, decision 0002), not measured; **[live]** measured on the test account; **[to check]** one of §13's live checks.

## 1. Why

Someone who keeps Proton as their calendar but works in Thunderbird (Apple Calendar later), or through an agent, cannot organise a meeting through pcb. Today:
- an event created in a calendar app with guests is refused (`pcb:attendee-change`);
- with the answers switch on, guests of meetings organised in Proton's web app are served with `SCHEDULE-AGENT=CLIENT`, so Thunderbird emails them itself. That works only if Thunderbird has a mail account for the Proton address (Proton Mail Bridge, paid plans), and pcb never knows whether they were told;
- agents cannot add guests at all (attendees are read-only over MCP).

Phases 1 and 2 (v0.9.0) let the person answer invitations. Phase 3 lets them invite: guests receive the invitation, its changes and its cancellation from the person's Proton address, exactly once, as if the person had used Proton's web app. Guests on Proton are linked to the meeting the way Proton links them, and every guest's answer comes back to the meeting (Proton does that on its servers, E20 15.5).

The rules of the feature (invitations design §1) hold: pcb gets **no button or command that acts on an event**; everything happens in the calendar app or through an agent [author]. pcb never changes the mailbox or a Proton account setting, and sends only what the person caused.

## 2. Goals and limits

Goals:
- **The invites switch**, per account, off by default [author, invitations design §8].
- **Calendar apps** (issue 126): in Thunderbird, a meeting created with guests, changed, given or relieved of guests, changed for one occurrence, or deleted, sends the right emails during the save [author, 2026-12-20], from the calendar's address. Proton guests are added as Proton's web app adds them.
- **CalDAV scheduling** (issue 127): RFC 6638's schedule outbox and inbox on the principal and free-busy through the outbox, so that Apple Calendar offers "Add invitees" and Thunderbird shows the person's own availability. Apple Calendar becomes a tested client once a Mac tester exists (decision 0026).
- **Agents** (a new issue, last in the phase) [author, 2026-12-20]: `event_create` and `event_update` take guests behind a separate capability, and the person confirms who is emailed before anything is sent.

Not in this phase:
- **A delay before sending**, so that quick corrections send one email [author, 2026-12-20: maybe later, if sending at once proves annoying].
- The person's Proton contacts: per-contact keys and encryption preferences are not read, as for answers (invitations design §6.4) [call].
- Guest roles beyond what the app sends (`ROLE` is kept as sent), rooms and resources, delegation, counter-proposals, `REFRESH`, contact groups.
- Inviting from a calendar the account does not own (a calendar shared with it) or on the compatibility URLs, which choose the account by password and never advertise scheduling (decision 0025): attendee changes stay refused there.
- Availability of external guests: Proton publishes only its own users' (§10).
- Changing an organised meeting's organizer.

Anti-goals (failure even if it works):
- An email the person did not cause; two emails for one save, retries included; an email for a save that was refused.
- Guests told of a change Proton does not hold, or Proton holding a guest that was never told, left unreported.
- An agent emailing anyone without the person's confirmation, unless the person granted it (`unconfirmed-invite`, §11).
- Mail volume that gets the account flagged (SPEC §3): a looping client must hit pcb's limit, not Proton's.
- The event's key sent where it is of no use (§7.3).

## 3. Facts this rests on

pcb today:
- `internal/proton/mail` sends one REPLY to one recipient, exactly once: a draft, its `invite.ics`, one send, each step journaled by the caller; a send whose answer is lost is read back (`Resolve`), never sent again (decision 0025). Recipient keys: internal for a Proton address, PGP/MIME for a published key, clear otherwise; no address book.
- The answer engine (`internal/service/answers.go`, `answerloop.go`, `answerplan.go`): one answer of the account at a time, `answers.sealed`, background retries 30 s, 2 min, 10 min, then hourly; alerts and an activity list in the CLI and `pcb-ui`; 20 replies an hour.
- The write planner refuses attendee changes (`RefuseAttendeeChange`, `internal/service/writeplan.go`): a new event with attendees, an attendee added or removed, a new exception with another attendee set. A new exception carries its master's attendees (`masterAttendees`). `ical.AttendeeChanges` (`internal/ical/write.go`) lists the changes.
- `events.WireEvent` has no `AddedProtonAttendees` or `RemovedAttendeeAddresses`.
- `calendar-auto-schedule` is advertised on the account's own URLs while the answers switch is on (`Hub.AnswersOn`), and meetings the account organises are then served with `SCHEDULE-AGENT=CLIENT` (`ical.ScheduleAgentClient`, render time).
- The calendar's address is known (`calendar.Access.AddressID`, the member's address).
- MCP grants: `freebusy` < `read` < `write`, plus `delete`, `unconfirmed-delete`, `respond`, `unconfirmed-respond` (SPEC §12). `event_update` has a dry run.

Thunderbird (E08 §5.1, §7):
- With `calendar-auto-schedule` in `OPTIONS`, Thunderbird sends no iMIP at all and expects the server to deliver invitations, updates and cancellations, except to attendees marked `SCHEDULE-AGENT=CLIENT`.
- Free-busy is a `POST` to the schedule outbox (`Originator`, `Recipient` headers, a `VFREEBUSY` request), used in the event dialog's attendee view, registered only when scheduling is advertised and the outbox URL and `calendar-user-address-set` are known.
- The event dialog's "notify attendees" box is stored as `X-MOZ-SEND-INVITATIONS` (E08 table, not measured with auto-scheduling).

Proton (E20, E21):
- Proton applies every guest's answer to the organizer's row on its servers, from a Proton or an external guest, without the email being opened [live, E20 15.5].
- Drafts then send carry calendar emails for a third-party session; `send/direct` is refused (400/2060) [live, E21].

Proton's web app as an organizer [source, read 2026-12-19 and 2026-12-20 at WebClients 2ec4a28]: see §7.1. Nothing of it is measured yet.

Apple Calendar: pcb on macOS is built in CI only and nobody on the project has a Mac (decision 0026); a tester is to come (`spec/HUMAN-CHECKS.md` step 17). Prior art (MIT): cal-gateway advertises `calendar-auto-schedule` with an always-empty inbox and an outbox that answers free-busy, which is what makes macOS enable "Add invitees"; carbonate sends REQUEST and CANCEL through drafts and adds Proton guests with `AddedProtonAttendees` [source, not measured].

## 4. Approaches

When the emails leave (author picked A, 2026-12-20):
- **A. During the save.** The calendar app's save waits for the emails. If none could leave, the save is refused and nothing changes; the app shows the error where the person acted. Builds on the answer engine. The cost: no second chance once saved, dragging a meeting in the calendar included, and a save takes a few seconds.
- B. About a minute after the save, merging quick successive changes into one email and dropping it if the meeting is deleted meanwhile. A failure is found later, outside the app; pcb must serve guests Proton does not hold yet; more to build. Kept for later if A proves annoying [author].
- C. The calendar app sends the emails itself (no `calendar-auto-schedule` for these meetings, as today). Dropped: nothing for agents or Apple Calendar, it needs Proton Mail Bridge, and pcb could never say whether guests were told.

Who may invite (author, 2026-12-20): calendar apps first, then agents as the last step of the phase, behind their own capability and the person's confirmation of the guest list.

## 5. The invites switch

- Per account, in `store.State` like `Answers` and `Aliases`, **off by default** [author]. CLI `pcb account invites on|off`, shown in `pcb account list`; ctl `PUT /v2/accounts/{id}/invites`, additive; the `pcb-ui` row of §12.
- **It needs the answers switch** [call]. Scheduling is advertised to a calendar app as a whole (`calendar-auto-schedule`): once it is, the app sends neither replies nor invitations, so pcb must handle both. Turning invites on while answers is off is refused (exit 2, "turn answering on first: `pcb account answers on`"); turning answers off turns invites off too, with one line saying so.
- Turning it on needs the mail scope, as answers does (exit 10 otherwise).
- **While it is on**, on the account's own URLs:
  - `SCHEDULE-AGENT=CLIENT` is no longer added to the guests of meetings the account organises (decision 0025);
  - `pcb:attendee-change` is lifted for meetings the account organises (§6), and each such save runs §7.
- **While it is off**, nothing changes from today: phase 2's behaviour, guests refused on new events.
- Turning it off stops new sends at once; a save already in flight finishes (§8).

## 6. Which events, and which organizer

- **An organised meeting** is an event whose ORGANIZER is one of the account's addresses, or that has none, in a calendar the account owns with write access. The rule mirrors the invitation rule (`invitedBy`): any other event with guests is an invitation and keeps §6.3 of the invitations design.
- **The organizer is the calendar's address** (`Access.AddressID`), as Proton's web app sets it (§7.1) [source]. A new meeting's ORGANIZER is set to it, with the address's display name as `CN`. A client that sent another of the account's addresses has it replaced, and sees the change at its next sync [call: Thunderbird takes the first `calendar-user-address-set` entry, which may not be the calendar's address; refusing would block the person with no way to pick]. A foreign ORGANIZER on a new event with guests stays refused (`pcb:invitation`): pcb never invites in someone else's name.
- **At most the mail setting `RecipientLimit` guests** (100 by default), as Proton's web app [source]: more is 403 `pcb:too-many-guests`. Duplicate addresses (by canonical address) count once; a second line for the same address is dropped [call]. The person's own addresses: §7.2.
- **The calendar's address must be active**: otherwise 403 `pcb:invites-address` [source: Proton cannot send from it].
- **Moving a meeting with guests to another calendar** is refused (403 `pcb:invites-move`) [call]: Proton's web app refuses it too ("adding participants while changing calendar", a hotfix to an API issue) [source], and in CalDAV a move is a new resource in one calendar plus a delete in the other, which would send a cancellation and a new invitation. pcb recognises it by the UID already held by another calendar of the account. What Thunderbird does when the move is refused is a live check [to check].

## 7. What a save does

### 7.1 Proton's web app as an organizer [source]

Read at WebClients 2ec4a28 (2026-12-20); paths in `spec/experiments/raw/2026-12-20-organizer-flows.md`.

- **Who.** The sender and ORGANIZER are the calendar member's address, not the default address; `CN` and From name are its display name, else the email. An inactive address cannot send. A calendar shared with the account cannot hold guests ("Creating invites in a shared calendar is not allowed"). At most the mail setting `RecipientLimit` guests, 100 by default. The person's own addresses, aliases included, are filtered out of the guests; duplicates are merged by canonical address.
- **A new meeting with guests**: a sync creates the event without its ATTENDEE lines (to get its `SharedEventID`), the REQUEST is sent, then a second sync adds the guests, with `AddedProtonAttendees` for every Proton guest.
- **A change**: the emails first, the sync after. Emails by group: a REQUEST to the guests who stay when something they see changed (an update), a REQUEST to the guests added (an invitation), a CANCEL to the guests removed. Only alarms or colour changed: no email.
- **What guests see**: time, all-day, recurrence rule, `SUMMARY`, `DESCRIPTION`, `LOCATION`, the conference ID and URL. **SEQUENCE** goes up by one only when the time, all-day or the rule changes (a rule that only loses occurrences does not count); then every guest's status is reset to needs-action.
- **One occurrence** of a series with guests (behind a Proton feature flag, `EditSingleOccurrenceWeb`): its guests cannot change, only the whole series' can. A first edit creates the exception row without ATTENDEE lines, sends one REQUEST carrying `RECURRENCE-ID` and no RRULE to all the occurrence's guests, then adds the guests (all Proton guests in `AddedProtonAttendees`). A later edit of that exception sends the REQUEST first and syncs after. A change of alarms only makes a personal exception (`IsPersonalSingleEdit`) and no email.
- **Deleting one occurrence**: a CANCEL with `RECURRENCE-ID` to its guests first; then the exception row, if any, is deleted and the master gets the EXDATE, with `CancelledOccurrenceContent` (the occurrence's signed shared part) when it has Proton guests. No REQUEST of the master.
- **"This and future"** is not offered on a series with guests.
- **Deleting the meeting**: a CANCEL to all guests, SEQUENCE up by one, then the delete.
- **All guests removed**: only a CANCEL to them, SEQUENCE unchanged; the sync carries `RemovedAttendeeAddresses`.
- **A guest that cannot be sent to** (key lookup error): a dialog "Participants cannot be notified", Continue removes them from the event and the send. A failed send shows "Invitation failed to be sent".
- **Transport**: `send/direct`, a plain-text body and one attachment `invite.ics`, `text/calendar; method=REQUEST|CANCEL`; packages per recipient from send preferences. pcb uses drafts instead: `send/direct` is refused to a third-party session (E21).
- **Availability**: `GET calendar/v1/{email}/busy-schedule` (`Start`, `End`, `Type` 0 to 3, `Timezone`), answering `IsDataAccessible` and `BusyTimeSlots`; "Availability unknown" when not accessible.

### 7.2 Each change and its emails

pcb compares the client's body with the stored event (`ical.AttendeeChanges` and the planner) and follows §7.1 [call, everywhere Proton's behaviour is known]. "Visible change" means §7.1's list; anything else (alarms, `TRANSP`, `X-MOZ-*`, a guest's `PARTSTAT`, `DTSTAMP`) sends nothing.

| The save | Proton, in order | Emails |
|---|---|---|
| New meeting with guests | create without guests; send; add the guests (`AddedProtonAttendees`) | REQUEST to all guests |
| Visible change, same guests | send; update | REQUEST to all guests; SEQUENCE +1 and statuses reset only for time, all-day or rule |
| Guests added (and maybe a visible change) | send; update with `AddedProtonAttendees` | REQUEST to the added; REQUEST to the others only if something visible changed |
| Guests removed | send; update with `RemovedAttendeeAddresses` | CANCEL to the removed, SEQUENCE unchanged; REQUEST to the others only if something visible changed |
| All guests removed | send; update | CANCEL to them; the event stays, without guests |
| Nothing visible changed | update, as today | none |
| One occurrence changed (new exception) | create the exception without guests; send; add its guests | REQUEST with `RECURRENCE-ID` to the series' guests |
| An existing exception changed | send; update | REQUEST with `RECURRENCE-ID` |
| One occurrence deleted (an EXDATE added to the master, Thunderbird's way) | send; delete the exception row if any; update the master (with `CancelledOccurrenceContent` when it has Proton guests) | CANCEL with `RECURRENCE-ID`, SEQUENCE the occurrence's +1; no REQUEST of the master |
| Meeting deleted | send; delete | CANCEL to all guests, SEQUENCE +1 |
| Series cut at a date (RRULE gains `UNTIL` or `COUNT`, Thunderbird's "this and future") | send; update | REQUEST to all guests, SEQUENCE +1 (the rule changed) [call: Proton does not offer it, but the result is a plain series change]; the new series the client creates next is a new meeting |

- **Guests differ on one occurrence only**: still refused (`pcb:attendee-change`), as Proton allows guest changes only on the whole series [call].
- **The person's own address among the guests** (Thunderbird adds the organizer as a `CHAIR` attendee): dropped, never stored nor emailed, as Proton filters it [call; what Thunderbird does when it comes back without it is a live check].
- **A guest pcb cannot send to** (Proton's key lookup answers an error, e.g. a Proton address that does not exist) [call]:
  - among the guests added: the save is refused, 403 `pcb:guest-unreachable` naming the address, nothing sent (a calendar app has no "continue anyway" dialog; the person fixes or removes the address);
  - among the guests who stay or are removed: skipped, the save goes on, and the activity names them (a guest whose address died must not stop the person from changing, removing or deleting the meeting; Proton's web app drops them too).
- **At most three emails per save**, one per group, sent in this order: the CANCEL to the removed guests, the REQUEST to the guests who stay, the REQUEST to the added guests [call: a cancellation that fails then fails before anything has left, so the removal is refused cleanly rather than half done].
- **A series with exceptions** (moved or edited occurrences) [call]:
  - a REQUEST for the series carries the master and every exception the client sent, as RFC 5546 §3.2.2 asks, so the guests' calendars keep the moved occurrences; an exception the client dropped is deleted, as pcb does today;
  - when the master's guests change, the same change is applied to each exception whose guests were the master's old list (Thunderbird may send them unchanged); an exception whose guests differ otherwise is still refused (`pcb:attendee-change`);
  - an added guest gets one REQUEST with the master and the exceptions; a removed guest one CANCEL for the whole UID.
- **A meeting that has ended** (its last occurrence is past) [call]: deleting it, deleting a past occurrence, or changing it while it stays in the past sends nothing and needs no `invite` capability; a change that brings it back into the future sends as usual. Tidying old meetings in a calendar app must not email guests about them, nor use up the rate (§8).

### 7.3 The emails

- **From** the calendar's address, From name its display name. **To**: every guest of the group in `To`, as Proton does (guests see each other, as in any invitation) [call]. One send, sealed per recipient (internal, PGP/MIME, clear: `mail.LookupRecipient`).
- **Subject** [call: English, like the replies]: "Invitation: Kick-off (Mon 9 Dec 2026 09:00)", "Updated: …", "Cancelled: …".
- **Body**, plain text, pcb's own wording [call]: who invites, to what, when (weekday, date, time and zone, or "all day"), where, and the description; for an update, which of title, time, place and description changed; for a cancellation, which event or occurrence.
- **`invite.ics`**, `text/calendar; method=REQUEST` or `CANCEL`; `VCALENDAR` with `PRODID` pcb's, `VERSION:2.0`, `METHOD`, `CALSCALE:GREGORIAN`, one `VTIMEZONE` per `TZID` used.
  - REQUEST: the event as stored, without alarms or personal parts: `UID`, `DTSTART`, `DTEND`, `RRULE`, `EXDATE` or `RECURRENCE-ID`, `SEQUENCE`, `DTSTAMP` (now), `SUMMARY`, `LOCATION`, `DESCRIPTION`, `ORGANIZER;CN=…`, each `ATTENDEE` with its `CN` as the client sent it, `ROLE`, `RSVP=TRUE`, `PARTSTAT` and `X-PM-TOKEN`, and `X-PM-SHARED-EVENT-ID`.
  - CANCEL: only `UID`, `DTSTART`, `DTEND`, `SEQUENCE`, `RECURRENCE-ID`, `ORGANIZER`, `RRULE`, `LOCATION`, `SUMMARY`, `COMMENT`, `DTSTAMP`, `X-PM-SHARED-EVENT-ID`, and bare `ATTENDEE` lines.
- **`X-PM-SESSION-KEY`** (the event's shared session key, in clear inside the ICS) goes in every REQUEST, to every guest of it, as Proton's web app does [call]. One email has one `invite.ics`, and splitting each group by kind of guest would double the emails and stop guests from seeing each other. The key decrypts only this event's shared parts, whose content the guest receives in the same ICS. If the early live check (§13, E24a) shows a Proton guest needs no more than `AddedProtonAttendees`, it is left out for everyone instead. `docs/security.md` says which.

### 7.4 Proton guests

- A guest is a Proton guest when `mail.LookupRecipient` answers the internal scheme (Proton's own rule: internal, or Proton with end-to-end mail encryption off).
- The sync carries, beside the parts pcb writes today, `AddedProtonAttendees` `[{Email, AddressKeyPacket}]` for newly invited Proton guests (the shared session key as a key packet to the guest's first address key), `RemovedAttendeeAddresses` for removed guests, and, on an occurrence deleted, `CancelledOccurrenceContent`. `events.WireEvent` gains them.
- `AttendeesEventContent` (the ATTENDEE lines with `X-PM-TOKEN`, without `PARTSTAT`, encrypted with the shared session key) and the clear `Attendees` list `{Token, Status, Comment}` (0 needs action, 1 tentative, 2 declined, 3 accepted) are written as the web app writes them. `X-PM-TOKEN` is the SHA-1 hex of UID and the canonical address, as pcb computes it for replies.
- External guests get no key packet; their answers reach the row through Proton (E20 15.5).

## 8. Sending during the save

- **One run per save**, and one sending run of the account at a time, answers included (the answer engine's lock) [call: one mailbox, one order].
- **The journal.** Each run gets a record in the account's sealed store (`invites.sealed`, beside `answers.sealed`) before any call: the UID, the calendar, the plan (each email: kind, recipients, its ICS), the draft IDs once created, and the step reached. A restart resumes from the step reached and never sends an email marked as possibly sent; it reads it back (`mail.Resolve`).
- **The order is Proton's** (§7.1): a new meeting is created without its guests, then the emails leave, then the guests are written; a change sends first and writes second; a delete sends first and deletes second.
- **The answer to the calendar app:**

The emails go in §7.2's order. A failed email does not stop the ones after it, once one has left [call]. A send that times out is resolved at once through its draft (`mail.Resolve`), as for answers. **The rule: once any email has surely left, Proton is written**, so that Proton never lags behind what guests were told.

| What happened | Answer | Then |
|---|---|---|
| Every email left, Proton written | 201 or 204 | activity entry |
| The first email did not leave | 502 `pcb:invitation-not-sent` | nothing else sent, nothing written; a meeting created without guests for the occasion is deleted again |
| The first email's outcome unknown | 504 `pcb:invitation-outcome-unknown` | nothing else sent, nothing written; resolved in the background: if it left, the rest of the run follows (other emails, then the write; alert `invitation-not-recorded` until done); if not, as the row above |
| One email left, a later one did not | 201 or 204, Proton written | the guests who stay and were not told: `SCHEDULE-STATUS:5.1` and "not told" (below); guests added whose invitation failed are not written into Proton at all; alert `guests-not-told` |
| One email left, a later one unknown | 201 or 204, Proton written | its guests are counted as told if it resolves sent, as the row above if not; alert `invitation-outcome-unknown` meanwhile |
| Emails left, Proton write failed | 204 | the write is retried in the background (30 s, 2 min, 10 min, hourly); alert `invitation-not-recorded` |

- **Guests added whose invitation failed are left out of Proton** [call]: written with `AddedProtonAttendees`, a Proton guest could find the meeting linked in its calendar with no email. The client sees them gone at its next sync, and the alert says to add them again.

- **Guests not told** (guests who stay and whose update failed). Each is recorded as not told [call]. pcb never sends again on its own (decision 0025's rule). The next save of that meeting that sends anything includes them, with the current version. The alert names them and says how: change the meeting, or remove and re-add them. It ends when they are told, removed, the meeting ends or is deleted, or the switch goes off.
- **A save while another run of the same meeting is unsettled** (outcome being resolved, or a write retried) is refused 503 `pcb:invitation-in-flight` [call]. Proton's version is served meanwhile; serving the journal's version instead is left out as more machinery than a few seconds' gap is worth.
- **Rate** [call]: at most 30 invitation emails an hour and 300 recipients a day per account, counted apart from the 20 replies an hour; beyond, 429 `pcb:too-many-invitations` with `Retry-After`. A person never sends that much; a looping client does.
- **Latency.** A save with guests waits for one key lookup per guest not seen before (cached for the run), one draft, attachment and send per email (at most three emails, §7.2), and one or two writes. How long Thunderbird waits before giving up is a live check [to check].

## 9. What the calendar app sees

- Guests' answers come from Proton's attendee statuses, as for any event (Proton applies them, E20 15.5). A client's edit of a guest's `PARTSTAT` is ignored [call].
- `SCHEDULE-STATUS:5.1` is served on guests not told, while they are [call: RFC 6638 §3.2.9; Apple Calendar shows it, Thunderbird ignores it]; nothing on the others. An address pcb cannot email at all is refused at the save (§7.2).
- `SCHEDULE-AGENT=CLIENT` or `NONE` sent on a guest: that guest is saved and never emailed (RFC 6638 §7.1).
- `X-MOZ-SEND-INVITATIONS:FALSE` (Thunderbird's unticked "notify attendees") is ignored and the emails leave [call, like Thunderbird's "Do not send a response", decision 0025 F1: with scheduling on the server, pcb would otherwise save guests nobody tells]. Whether Thunderbird even sends it with scheduling on is a live check [to check]; `docs/thunderbird.md` says so.

## 10. CalDAV scheduling (issue 127)

- **Principal**: `C:schedule-inbox-URL` and `C:schedule-outbox-URL` (under the account's own URL), `C:calendar-user-type` `INDIVIDUAL`, the existing `calendar-user-address-set`. Served only while invites is on [call: Thunderbird registers a free-busy provider as soon as they exist, E08 §7].
- **Inbox**: an empty calendar collection, always [call, as cal-gateway]: Proton adds invitations to the calendar itself (E20), so the inbox has nothing to hold.
- **Outbox `POST`**: a `VFREEBUSY` request answers a `C:schedule-response`, one entry per `Recipient`:
  - the account's own addresses: its busy time from its own calendars (the free-busy-query code of decision 0024);
  - a Proton user: Proton's `busy-schedule` (§7.1, four calls per guest, one per `Type`), when `IsDataAccessible` [call; whether a third-party session may call it is a live check, to check];
  - anyone else, or data not accessible: `3.8;No authority` (RFC 6638 §3.2.9), which Thunderbird shows as unknown.

  The request's window is capped at 60 days and its recipients at 20 [call: Thunderbird asks for the view it shows].
- **Any other outbox `POST`** (an iTIP REQUEST posted by a client doing its own scheduling) is 403 `C:valid-scheduling-message` [call: pcb schedules on PUT].
- `OPTIONS` keeps `calendar-auto-schedule` only (decision 0025); `calendar-schedule` is not advertised [call: it switches Thunderbird to inbox polling].
- **Apple Calendar**: built to RFC 6638 and tested against recorded Apple requests if a public capture exists, else against the RFC. The live check (§13) waits for a Mac tester; until then `docs/` says Apple Calendar is untested.

## 11. Agents (MCP)

- **Capability `invite`** (brings `write`) and **`unconfirmed-invite`** (brings `invite`). The `full` profile includes `invite`, never `unconfirmed-invite`, as for `delete` and `respond` [call]. Older tokens keep working without it.
- `event_create` and `event_update` take `attendees`: a list of `{email, name?}`; `event_update` with a list replaces the guests.
- **Any call that would email someone needs `invite`** [call, from the author's rule of a separate permission], with the invites switch on: adding or removing guests, a change guests see (§7.2) to a meeting with guests, and `event_delete` of a meeting with guests still to come. Without it: refused `pcb:needs-invite`. A change nobody is emailed about (alarms, a meeting that has ended) needs what it needs today. Tokens without `invite` therefore lose visible changes to meetings with guests once the switch is on: until now such a change left the guests uninformed.
- **With the switch off**, nothing changes from today: guests refused on new events, and a change to a meeting with guests saved without telling them; the tool's result then says "guests were not told: inviting is off for this account" [call: refusing it would be a behaviour change outside phase 3's switch].
- **Confirmation.** Any call that would email anyone asks the person by form elicitation, as `event_delete` does, naming each email: "Send an invitation for Kick-off (Mon 9 Dec 09:00) to bob@example.org and carol@example.com?", "Send the change to 3 guests?", "Tell dave@example.net he is no longer invited?". Declined: nothing written or sent. A client that cannot ask is refused unless the grant holds `unconfirmed-invite`.
- `event_delete` of a meeting with guests names the cancellation in its existing confirmation. `unconfirmed-delete` does not cover the email: unasked, it also needs `unconfirmed-invite`.
- `event_update`'s dry run lists the emails that would leave, and asks nothing.
- Refused while the account's invites switch is off ("inviting guests is off for this account: `pcb account invites on`").

## 12. pcb-ui and the CLI

- In the **Invitations** block (invitations design §7.1), under "Answer invitations from my calendar apps":

```
├───────────────────────────────────────────────────────────────┤
│ Send invitations from my calendar apps                 ( o)   │
│ When you add guests to a meeting in your calendar app, or an  │
│ agent does with your confirmation, pcb emails them from your  │
│ calendar's address: invitations, changes and cancellations.   │
├───────────────────────────────────────────────────────────────┤
```

- Disabled with its reason while answering is off ("Turn on answering first") or Proton gives no mail scope.
- **Activity** (the existing list): "Kick-off: invitation sent to 2 guests", "Kick-off: change sent to 3 guests", "Kick-off: cancellation sent to 3 guests", "Demo: not sent (Proton refused it), nothing changed", "Demo: bob@example.org not told". Counterparties are counted, not listed, beyond two [call].
- **Alerts**: `invitation-outcome-unknown` (error), `invitation-not-recorded` (warning, error after 24 h), `guests-not-told` (warning). Ends as in §8.

## 13. Live checks (E24, `spec/HUMAN-CHECKS.md` step 18)

**E24a, early: a `pcb-lab` probe session before 3c is built** [call: §7.1 is read, not measured, and three of its facts would redesign 3b and 3c if wrong]. From pcb's session: a REQUEST and a CANCEL through drafts to both counterparties (rendered in Gmail; added in the Proton counterparty's calendar); a meeting written with `AddedProtonAttendees` and `AttendeesEventContent`, then the Proton guest's answer read back; the same with and without `X-PM-SESSION-KEY`; one `busy-schedule` call on the Proton counterparty. About thirty minutes of the author's time to read the two inboxes.

**E24b, at the end (3g)**, the steps below.

Test account only, one login per lab run (AGENTS.md); the counterparties of E20 and E21: the second Proton account and the author's Gmail mailbox, never written into the repository. The author sits in Thunderbird and reads the counterparties' inboxes; the agent drives MCP.

1. Invites off, answers on: a meeting with guests created in Proton's web app, changed in Thunderbird: Thunderbird emails the guests itself (E21 F3, moved here).
2. Invites on: a meeting created in Thunderbird with both counterparties. Gmail renders the invitation; the Proton counterparty sees it linked in its calendar; both answers come back to Thunderbird.
3. Change the time (update, SEQUENCE up), then the title only (update, SEQUENCE unchanged).
4. Add a guest, remove a guest.
5. A weekly series: move one occurrence, delete one occurrence, add a guest to the series with the moved occurrence in place, then delete the series.
5b. Delete a meeting that has ended: no email.
6. Delete a single meeting.
7. Move a meeting with guests to another calendar in Thunderbird: refused, and what Thunderbird does then.
8. `X-MOZ-SEND-INVITATIONS` with "notify attendees" unticked.
9. Free-busy in Thunderbird's attendee view: the account itself, the Proton counterparty (`busy-schedule` from pcb's session), Gmail (unknown).
10. A guest address that cannot receive: what Proton's send answers, and `SCHEDULE-STATUS` in Thunderbird.
11. The meeting in Proton's web app after pcb's writes: guests and answers shown, and a change made there still emails the guests.
12. Save time in Thunderbird with three guests.
13. An agent creates and updates a meeting with guests, with and without confirmation.
14. Apple Calendar on macOS ("Add invitees", free-busy, Accept and Decline): step 17's tester, when one exists.

## 14. Building it

New sub-issues of the epic, to open once this design is approved, in this order:

| # | Title | Depends on |
|---|---|---|
| 3a′ | 🧪 E24a: what Proton takes from pcb's session as an organizer (§13) | — |
| 3b | ✨ Send invitations, changes and cancellations through Proton, exactly once (`internal/proton/mail`: several recipients, REQUEST, CANCEL) | — |
| 3c | ✨ Invite guests from CalDAV clients (the invites switch, §5 to §9), replaces https://github.com/Barben360/proton-calendar-bridge/issues/126 | 3a′, 3b |
| 3d | ✨ The invites switch, activity and alerts in pcb-ui and the CLI | 3c |
| 3e | ✨ CalDAV scheduling (RFC 6638 outbox, inbox, free-busy), https://github.com/Barben360/proton-calendar-bridge/issues/127 | 3c |
| 3f | ✨ MCP guests: `attendees` on `event_create` and `event_update`, capabilities `invite` and `unconfirmed-invite` | 3c |
| 3g | 🧪 Live check E24b and decision 0029 | 3b to 3f |

Tests: against the fake Proton (`internal/proton/protontest`), with routes for `AddedProtonAttendees` and `RemovedAttendeeAddresses`, several-recipient sends, and fault injection on each email and each write. Each row of §7.2 and §8's table, each refusal, and a restart at each step of the journal has a test.

## 15. Left to the builder

- Package, type and file names; the JSON shape of `invites.sealed`.
- The plain-text body's wording, within §7.3.
- The activity wording, within §12.
- ctl and `--json` field names, following `answers` and `aliases`.

## 16. Documents to update (with each pull request)

`docs/thunderbird.md` (inviting, the notify box, moving between calendars), `docs/agents.md` (guests, `invite`), `docs/desktop.md` (the row), `docs/commands.md`, `docs/security.md` (pcb emails guests, what the emails carry), `docs/troubleshooting.md` (the three alerts), README, SPEC §3, §9, §12, `spec/mapping.md` §7 and §8, `spec/OPEN.md`, decision 0029.

## 17. Builder check (2026-12-21)

A fresh reviewer read this document as its builder. Its questions, and where each is settled (all [call]s, open to the author):

| Question | Settled in |
|---|---|
| `X-PM-SESSION-KEY` to Proton guests only, yet one email per group | §7.3: to every guest, as Proton, unless E24a shows it unneeded |
| Several emails in one save, some failing | §7.2 (order: CANCEL first) and §8 (once one email left, Proton is written; failed added guests left out) |
| A guest pcb cannot reach, on a removal or a delete | §7.2: only added guests block the save |
| Series with moved occurrences | §7.2: REQUEST carries the exceptions; guest changes follow onto matching exceptions |
| Meetings that have ended | §7.2: nothing sent, no rate used |
| Which agent capability covers which email | §11: every email needs `invite`; `unconfirmed-delete` does not cover a cancellation |
| Live checks only at the end | §13: E24a before 3c |
| Changes where pcb does not send | §11: unchanged with the switch off, said in the tool's result; CalDAV clients email themselves there, as today |
