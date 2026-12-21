# Proton's web app as an organizer — source reading

- **Date**: 2026-12-20
- **Source**: ProtonMail/WebClients at 2ec4a28885252c5ee6b86e0f9c15b971fbe178c6 (GPL-3.0), read and never copied (decision 0002). Behaviour described in our own words; nothing here is measured.
- **For**: `spec/designs/2026-12-20-invites-design.md` §7.1

`eA/` is `applications/calendar/src/app/containers/calendar/eventActions/`; `pc/` is `packages/calendar/`.

| Topic | What the web app does | Where |
|---|---|---|
| Gate on single edits | Editing one occurrence of a series with guests needs the `EditSingleOccurrenceWeb` flag; adding or removing guests forces "all occurrences" | `InteractiveCalendarView.tsx` ~380; `eA/getSaveEventActions.ts` 449-457 |
| First edit of one occurrence | Exception built from the form, `RECURRENCE-ID` the occurrence's start, no RRULE/EXDATE; SEQUENCE = master's, +1 on time/all-day/rule change; a master without SEQUENCE gets 0 first | `eA/getSaveRecurringEventActions.ts` 144-154, 281-354; `eA/sequence.ts` 19-43 |
| Its emails | Visible change forces an invitation type; exception created without ATTENDEE lines; one REQUEST with `RECURRENCE-ID` to its guests; then the guests added, every Proton guest in `AddedProtonAttendees`; alarms-only change: personal exception, no email | `eA/getSaveEventActionsHelpers.ts` 41-220; `eA/inviteActions.ts` 170-186 |
| Existing exception | REQUEST first, sync after; a personal exception is treated as a new invitation | `eA/getSaveRecurringEventActions.ts` 159-279 |
| Delete one occurrence | CANCEL with `RECURRENCE-ID` (SEQUENCE master+1, then +1 again on the CANCEL path); then exception row deleted, EXDATE on master, `CancelledOccurrenceContent` when Proton guests; no REQUEST of the master | `eA/getDeleteRecurringEventActions.ts` 74-174; `eA/inviteActions.ts` 584-587 |
| This and future | Not offered with guests (edit or delete) | `eA/getRecurringSaveType.ts` 50-51; `eA/getDeleteEventActions.ts` 233 |
| Visible fields | time, rule, SUMMARY, DESCRIPTION, LOCATION, conference ID and URL; PARTSTAT reset when SEQUENCE rises | `pc/mailIntegration/invite.ts` 951-1010 |
| Subject and body | Invitation / update / cancellation wordings, localised; update body lists changed fields | `pc/mailIntegration/invite.ts` 487-527, 545-908 |
| ICS | REQUEST: event minus alarms and colour, with `X-PM-SHARED-EVENT-ID`, `X-PM-SESSION-KEY`; CANCEL: fixed property list, `X-PM-SHARED-EVENT-ID` only, bare ATTENDEEs | `pc/mailIntegration/invite.ts` 237-347 |
| ORGANIZER, ATTENDEE | Calendar member's address, CN its display name; ATTENDEE CN = email, ROLE, RSVP=TRUE, PARTSTAT, X-PM-TOKEN | `modelToProperties.ts` 90-115; `pc/attendees.ts` 323-332 |
| Sender | The calendar member's address; refused when inactive | `eA/getSaveEventActions.ts` 219-239; `eA/inviteActions.ts` 469-477 |
| Transport | `send/direct`, plain text, `invite.ics` as `text/calendar; method=…`, packages from send preferences | `packages/calendar-settings/hooks/useSendIcs.ts` |
| Sync fields | `AttendeesEventContent`, `Attendees {Token, Status, Comment}` (0 needs action, 1 tentative, 2 declined, 3 accepted), `AddedProtonAttendees {Email, AddressKeyPacket}`, `RemovedAttendeeAddresses`, `CancelledOccurrenceContent` | `pc/formatData.ts` 54-142; `getSyncMultipleEventsPayload.ts` 201-300 |
| Token | SHA-1 hex of UID + canonical email | `pc/attendees.ts` 39-44, 243-290 |
| Key packet | Shared session key to the guest's first address key; only newly invited Proton guests | `packages/shared/lib/calendar/crypto/encrypt.ts` 66-99; `eA/inviteActions.ts` 153-234 |
| All guests removed | CANCEL to them with SEQUENCE unchanged; `RemovedAttendeeAddresses` | `eA/inviteActions.ts` 236-306, 650-751 |
| Guest checks | Own addresses filtered; invalid refused; duplicates by canonical email; shared calendar refused; at most `RecipientLimit` (100) | `ParticipantsInput.tsx`; `eventModal/helpers.ts` 5-28 |
| Unreachable guests | "Participants cannot be notified" dialog; Continue removes them | `SendWithErrorsConfirmationModal.tsx`; `helpers/sendPreferences.ts` |
| Availability | `GET calendar/v1/{email}/busy-schedule` (Start, End, Type 0-3, Timezone) → `IsDataAccessible`, `BusyTimeSlots` | `packages/shared/lib/api/calendars.ts` 370-374; `busySlotsListener.helpers.ts` 121-160 |
