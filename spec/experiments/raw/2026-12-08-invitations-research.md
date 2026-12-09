# iMIP/iTIP invitations in pcb: research (Q1–Q5)

Date: 2026-12-08. Read-only study: no live Proton call was made and the repository was not modified. ProtonMail/WebClients and ProtonMail/proton-bridge are GPL-3.0: they were read only, and behaviour is described in my own words (no code copied).

Sources (versions as read):
- **WC** = ProtonMail/WebClients https://github.com/ProtonMail/WebClients, commit `c23fb0f2fd1b5bec956a355eaa6b22eece8e9c60` (2026-12-08). Paths are relative to the repo root.
- **GPA** = ProtonMail/go-proton-api `v0.0.0-20261022084531-3f8fbebac58d` (the version in pcb's go.mod), read from the module cache. MIT (`LICENSE`: "The MIT License (MIT)", © 2020 James Houlahan, © 2022 Proton AG).
- **calgw** = jmdlab/cal-gateway, commit `7bc5335437705bd41158bba2d7877bf8589e9943` (2026-11-30). MIT.
- **carbonate** = develonrails/carbonate, commit `d16341ed56b5f93fff5093b0ddcc46622a0848b8` (2026-12-08). MIT.
- **bridge** = ProtonMail/proton-bridge, commit `36d7b6a63256bbf4cf0b3fba9bb7854db32abff2` (2026-11-06). GPL-3.0, read only.
- Proton support pages (fetched 2026-12-08): https://proton.me/support/auto-add-invites , https://proton.me/support/add-event-from-inbox , https://proton.me/support/update-an-invitation-to-an-event/

Legend: [source] = read in the code at the cited line; [doc] = official Proton page; [claim: X live] = project X says it verified this against a real account; [inferred] = my reading, not tested; **UNSETTLED** = could not settle without a live check.

---

## Facts that most affect the design (read this first)

1. **Proton already applies many invitations server-side, before any client opens the email.** The calendar user setting `AutoImportInvite` ("Add to calendar and mark as pending") is **on by default**. When it is on, "Event invites that arrive in your Proton Mail inbox are now automatically added to your calendar", and "All event updates will also be automatically reflected in your calendar" [doc: auto-add-invites]. "The calendar will automatically update if you or the event organizer changes or cancels the event" [doc: add-event-from-inbox]. The web client contains no code that acts on `AutoImportInvite`: it only reads and toggles it (`packages/calendar-settings/settings/CalendarInvitationsSection.tsx:28,81-100`; the interface is at `packages/shared/lib/interfaces/calendar/Calendar.ts:50-51`). So the import is done on Proton's backend [inferred, strong]. A search-engine snippet attributed to Proton support said that updates from *encrypted* external providers apply only after the email is opened (the server cannot read a PGP-encrypted invitation). I could not find that sentence on the live English pages, so it is **unverified**.
   → Phase 1 may be largely redundant whenever `AutoImportInvite=1`: pcb's existing calendar feed would see the rows Proton creates and updates. A live check must settle what exactly the server does (external REQUEST update, CANCEL, a new REQUEST, the setting off) before building a mail watcher.
2. **Auto-added rows are "AddressKeyPacket rows".** The web client's helper that names them is `getIsAutoAddedInvite` = the row has both `AddressKeyPacket` and `AddressID` (`packages/calendar/apiModels.ts:17-20`). Their shared session key is wrapped to the *address* key (not the calendar key), so they are decrypted with the address keys (`packages/calendar/crypto/keys/helpers.ts:30-55`). Before the user answers, the client "upgrades" the row: `PUT /calendar/v1/{cal}/events/{id}/upgrade` with body `{SharedKeyPacket}`, the shared session key re-wrapped to the calendar's primary key (`packages/calendar/sync/reencrypt.ts:11-30`; route at `packages/shared/lib/api/calendars.ts:251-259`; called from `applications/mail/src/app/hooks/useInviteButtons.ts:246-275` and from the calendar app at `applications/calendar/src/app/containers/calendar/InteractiveCalendarView.tsx:1698-1716`). pcb today treats AddressKeyPacket rows as foreign and read-only (m4-research §B), so RSVP needs this upgrade step.
3. **Proton-to-Proton invitations are kept in sync server-side.** The organizer's write carries `AddedProtonAttendees[{Email, AddressKeyPacket}]` (built in `packages/calendar/formatData.ts:130-139`). In the code's own words, internal attendees get "the address public key needed to auto-add the event to their calendar"; "Genuine external attendees are not auto-added" (`applications/calendar/src/app/containers/calendar/eventActions/inviteActions.ts:188-234`). For linked events (the row's `SharedEventID` equals the ICS's `X-PM-SHARED-EVENT-ID`), the mail widget applies **nothing** from REQUEST or CANCEL emails, and nothing from REPLYs carrying `X-PM-PROTON-REPLY:true` (`applications/mail/src/app/helpers/calendar/invite.ts:285-307`, used at `inviteApi.ts:493-501`). An attendee's PUT on its own linked row "notif[ies] the organizer for Proton-Proton invites" (`applications/calendar/src/app/containers/calendar/eventActions/getDeleteEventActions.ts:77-87`), and for such invites "the interaction does not happen via email" (`useInviteButtons.ts:284-308`). So shared content and attendee statuses propagate server-side [inferred, strong].
4. **When the setting is off or the server did not act, the web client does the update when the message is opened, never in the background.** The widget mounts only for a received, loaded message (`applications/mail/src/app/components/message/extrasHeader/HeaderExtra.tsx:47-60,86`). It then auto-applies updates to existing rows (§Q1.2). A new REQUEST with no row is never added without a click. No background mail processing exists in the client [source: no code path other than the widget calls `updateEventInvitation`].
5. **The web client does not check sender authenticity before applying an invitation** (§Q5). It never looks at spam, phishing or DMARC flags, never verifies a signature, never checks that ORGANIZER equals the sender for REQUEST or CANCEL, and the widget also runs in Spam. The only exception is the soft-deleted folder (`HeaderExtra.tsx:53-60`). It relies on UID knowledge, SEQUENCE/DTSTAMP ordering and Proton's inbound filtering. pcb, acting without a human looking, should be stricter.
6. **go-proton-api (MIT) covers the mail side, minus two gaps.**
   - It has: the event loop, message fetch, attachment download and decrypt, drafts with send packages, and recipient key lookup.
   - Gap 1: it drops the message metadata `AttachmentInfo`/`AttachmentsMetadata` and the sender's `IsProton`.
   - Gap 2: it has no `send/direct`.
   - pcb already uses its own HTTP client for calendar (`internal/proton/api`) and go-proton-api for auth. Only `internal/cli` is banned from importing it (`internal/cli/arch_test.go:22`).
7. **Mail scope for the `Other` app version is UNSETTLED.** Nothing in the code reports scopes, and pcb has never recorded the scope list (`spec/experiments/E03-client-identity.md:11,47,67`: "scope list … measured at the live run", not written up yet). caloxide's `external-drive` identity lost calendar scope (9100) (E03 table, line 20), so the scope depends on the app version. Mail endpoints with `Other` must be probed live.

---

## Q1. Proton's behaviour

### 1.1 Server-side (without opening the email)
- **Auto-add (setting `AutoImportInvite`, default on).**
  - Invites arriving in the inbox are added as pending, and "you still need to respond to the invite for the host to see your participation" [doc: auto-add-invites].
  - "All event updates will also be automatically reflected in your calendar" [doc].
  - "there's no way to fully remove a pending invite … even after clicking 'No,' the event will remain in your calendar, shown as crossed out" [doc].
  - Path: Settings → General → Invitations, toggle "Add to the calendar and mark as pending"; it can be disabled on web and Android [doc].
  - Client side: the setting is a server field (`CalendarUserSettings.AutoImportInvite: number`, `packages/shared/lib/interfaces/calendar/Calendar.ts:51`). The tooltip reads "You still need to reply to invitations for the host to see your response" (`CalendarInvitationsSection.tsx:81-87`). Default object value 0 (`packages/calendar/calendar.ts:252`); that is the client's fallback, not the account default [source].
  - Cancellations: [doc: add-event-from-inbox] says the calendar updates "if you or the event organizer changes or cancels the event". The auto-add page itself does not mention cancellations.
  - **UNSETTLED**:
    - for an external organizer (e.g. Google): whether CANCEL deletes the row or sets STATUS:CANCELLED, and whether an update with a higher SEQUENCE resets PARTSTAT;
    - whether the server acts on mail delivered to Spam;
    - whether a REPLY to an event the user organizes (external attendee) updates the organizer's row server-side; cal-gateway believes it does not (its FEATURE-MATRIX:183 [claim from source reading, live probe pending: calgw `internal/caldav/liveinvite_test.go:426-437`]);
    - what happens when the setting is off.
- **Internal (Proton-to-Proton).**
  - The organizer's sync write includes `AddedProtonAttendees` with the shared session key wrapped to each internal attendee's address key. The backend then inserts a row in the attendee's default calendar: an "auto-added invite" with `AddressKeyPacket` + `AddressID` (`inviteActions.ts:188-234`; `formatData.ts:130-139`; `apiModels.ts:17-20`) [source + inferred].
  - Rows carry `IsProtonProtonInvite: 1|0` (`packages/shared/lib/interfaces/calendar/Event.ts:78`).
  - The rows are linked by `SharedEventID`. Updates and attendee statuses propagate server-side (fact 3 above) [inferred, strong].
  - Attendee rows in calendars the user does not own (shared calendars) cannot be decrypted, and the UI hides them (`applications/calendar/src/app/containers/calendar/eventStore/getCalendarEvents.ts:63-70`).
  - Internal users who disabled mail E2EE ("external forwarding") are reported as external by send preferences but still auto-added (`inviteActions.ts:147-150,215-223`).

### 1.2 What the web app does when the email is opened
Flow: `ExtraEvents` (`applications/mail/src/app/components/message/extrasHeader/components/ExtraEvents.tsx:101-299`):
- It picks attachments whose **name** ends in `.ics/.ical/.ifb/.icalendar`: `filterAttachmentsForEvents` (`applications/mail/src/app/helpers/calendar/invite.ts:181-182`; extension list at `packages/shared/lib/calendar/constants.ts:217`).
- It prefers `text/calendar` MIME on duplicate UIDs (`ExtraEvents.tsx:156-165`).
- It decrypts and parses each one, and dedups by UID.
- It skips messages with a decryption error or bounced messages (`:98-117`).

`ExtraEvent` then (`components/calendar/ExtraEvent.tsx:135-300`):
1. `fetchEventInvitation` looks up rows with the same UID **only in the user's owned personal calendars** (`inviteApi.ts:91-96,118-198,221-310`, via `getPaginatedEventsByUID`). A RECURRENCE-ID lookup includes Outlook all-day recovery.
2. If a row exists and the calendar is usable, it calls `updateEventInvitation` **automatically** (`ExtraEvent.tsx:218-243`). If no row exists: "treat as a new invitation" and do nothing until the user clicks (`:218-227`).

`updateEventInvitation` (`inviteApi.ts:460-741`), common guard (`:486-501`). It does nothing when:
- the calendar is disabled;
- the invitation is **outdated**: attendee mode: ICS SEQUENCE < row's, or ICS DTSTAMP < row's; organizer mode: SEQUENCE lower, or DTSTAMP < the attendee's `UpdateTime` (`invite.ts:231-259`);
- it is "from the future" (organizer mode, ICS SEQUENCE > row's) (`invite.ts:261-279`);
- the row is already cancelled;
- the attendee is missing in the ICS or in the row;
- it is a linked Proton invite (`getIsProtonInvite`, `invite.ts:285-307`).

Mode: organizer mode iff the ICS ORGANIZER (canonicalised) equals the message's `X-Original-To` header (`invite.ts:216-222,454-456`; `getOriginalTo` = parsed header `X-Original-To`, `packages/shared/lib/mail/messages.ts:131-133`).

| Case | What the client does | Evidence |
|---|---|---|
| **Organizer update (REQUEST) for a row that exists** (attendee mode) | Compares ICS vs row. Breaking change = DTSTAMP newer **and** SEQUENCE higher → `RESET_PARTSTAT`. Non-breaking = DTSTAMP newer and any of date-times, SUMMARY, DESCRIPTION, LOCATION, RRULE or the other attendees changed → `KEEP_PARTSTAT`. Otherwise nothing. On change: build the new VEVENT from the **ICS** plus the row's VALARMs, recompute alarms (dropped if the new PARTSTAT is DECLINED/NEEDS-ACTION; calendar defaults added if newly accepted), set own PARTSTAT (the ICS value), add X-PM-TOKENs, then **one sync call**: delete the existing single-edit rows of the series + update the row. A REQUEST for one occurrence of a series that has no single-edit row creates the single-edit row (`IsOrganizer:0`, key packets). | `inviteApi.ts:571-670`, `327-443` |
| **CANCEL** (attendee mode) | Not deleted. The row is **rewritten with `STATUS:CANCELLED`** (row VEVENT + ICS DTSTAMP + ICS SEQUENCE), alarms dropped (partstat treated as DECLINED), via sync update. For an occurrence: a cancelled single-edit row is created (from the ICS, RRULE stripped) unless the parent already has that EXDATE. If already cancelled: nothing. | `inviteApi.ts:672-739` |
| **New REQUEST** (no row) | Nothing automatic. Accept/Tentative/Decline creates the row (§Q2.3) and sends a REPLY. A REQUEST re-inviting to a row the user had cancelled ("reinvite"): delete the old row, then create (`ExtraEvent.tsx:179-184`; `useInviteButtons.ts:277-282`). | `ExtraEvent.tsx:218-227` |
| **REPLY from an attendee** (organizer mode) | The attendee is the one whose address equals the **message Sender** (`findAttendee(Sender.Address)`, `invite.ts:489-503`); otherwise "party crasher", nothing applied. Skipped if: it targets an occurrence (RECURRENCE-ID: "Replies to single edits not supported"), ICS DTSTAMP ≤ the attendee's `UpdateTime`, or it is a Proton reply. Otherwise **`PUT /calendar/v1/{cal}/events/{event}/attendees/{attendeeID}` `{Status, UpdateTime}`**, where UpdateTime = ICS DTSTAMP (else the message time) and the attendee ID is found by matching `Token` in `AttendeesInfo`. A COUNTER whose PARTSTAT is ACCEPTED/DECLINED/TENTATIVE is treated like a REPLY. | `inviteApi.ts:503-569`, `358-374` |
| **ADD** | Valid method (organizer methods REQUEST/CANCEL/ADD, `packages/shared/lib/calendar/constants.ts:90-94`; check `packages/calendar/vcalHelper.ts:147-153`), but `updateEventInvitation` handles only REQUEST and CANCEL, so ADD → nothing. | `inviteApi.ts:571,672,740` |
| Yahoo ICS without a fresh DTSTAMP | DTSTAMP replaced with the message time. | `invite.ts:681-686` |

Other client behaviours:
- No ORGANIZER in the ICS: guessed as `X-Original-To` for attendee methods, else the Sender (`invite.ts:789-796`). If the user is also not an attendee (forwarded invite) → error "missing original organizer" (`invite.ts:620-635`).
- Forwarded invites (user not in ATTENDEE): "party crasher". A fake self attendee is added so the user can still answer, except for Proton UIDs and SimpleLogin senders (`invite.ts:515-531`). [doc: add-event-from-inbox]: "You cannot respond to invitations forwarded to your Proton Mail inbox from another email address."

### 1.3 Settings involved
- `AutoImportInvite` (above).
- `InviteLocale`: the language of invitation and response emails (`CalendarInvitationsSection.tsx:55-77`).
- **No "auto-delete responded invitation emails" setting** exists in WC: no match in `packages/shared/lib/interfaces/MailSettings.ts` or the mail settings packages [source: grep negative].
- Mail `Sign` decides whether ICS emails are signed (`packages/calendar-settings/hooks/useSendIcs.ts:69,101`). `AutoSaveContacts` is forced off for REPLY (`:143-144`).

---

## Q2. API calls and data, per case (web app)

### 2.1 Endpoints
| Purpose | Call | Evidence |
|---|---|---|
| Find rows by UID (personal calendars) | `GET /calendar/v1/events?UID=…[&RecurrenceID=…]` (paginated helper) | `packages/shared/lib/api/calendars.ts:212-216`; `inviteApi.ts:91-152` |
| Create / update / delete rows | `PUT /calendar/v1/{cal}/events/sync` `{MemberID, Events[]}` | `calendars.ts:296-300` |
| Attendee status | `PUT /calendar/v1/{cal}/events/{event}/attendees/{attendeeID}` `{Status, UpdateTime, Comment?}` | `calendars.ts:230-239` |
| Personal part (alarms, colour) | `PUT /calendar/v1/{cal}/events/{event}/personal` `{Notifications, Color}` | `calendars.ts:218-222` |
| Upgrade an auto-added row | `PUT /calendar/v1/{cal}/events/{event}/upgrade` `{SharedKeyPacket}` | `calendars.ts:251-259`; `packages/calendar/sync/reencrypt.ts` |
| More attendees (paging) | `GET /calendar/v1/{cal}/events/{event}/attendees?Page=` | `calendars.ts:224-228` |
| Canonical emails (for tokens) | `GET /core/v4/addresses/canonical?Emails[]=…` | `packages/shared/lib/api/addresses.ts:72-74` |
| Send the iTIP email | `POST /mail/v4/messages/send/direct` `{Message, ParentID, Action, AttachmentKeys, AutoSaveContacts, Packages}` (no draft) | `packages/shared/lib/api/messages.ts:112-125`; `useSendIcs.ts:140-152` |

Status codes: `ATTENDEE_STATUS_API` NEEDS_ACTION=0, TENTATIVE=1, DECLINED=2, ACCEPTED=3 (`packages/shared/lib/calendar/constants.ts:129-134`; mapping in `packages/calendar/attendees.ts:46-70`).

### 2.2 Updating an existing invitation row (attendee mode, external organizer)
- Keys: `getCreationKeys` with the row reads the existing shared and calendar session keys. It decrypts with the **address keys if the row is auto-added (AddressKeyPacket)**, else with the calendar keys (`packages/calendar/crypto/keys/helpers.ts:30-55,56-104`). It signs with the primary address key and encrypts to the calendar's primary key.
- Body: `createCalendarEvent(isCreateEvent:false, isAttendee:true)` reseals every part with the same session keys and sends **no key packets on update** (`packages/calendar/serialize.ts:47-131`, packets only when create or switch). Sync entry: `{ID, Event:{Permissions:1, …parts}}` with `IsOrganizer` absent (`inviteApi.ts:430-433`).
- Parts resealed: shared signed, shared encrypted, calendar signed/encrypted, attendees encrypted part (shared session key), plus the clear `Attendees[{Token, Status, Comment}]` (`packages/calendar/formatData.ts:110-123`) and Notifications/Color.
- With a linked Proton invite the client does not write (fact 3).
- Note: on update the shared parts are re-signed by the **attendee's** address key [source: `serialize.ts` signs with `privateKey` = attendee's primary address key]. So an attendee copy of an external invite holds the attendee's own signature, not the organizer's.

### 2.3 Accepting a new invite (creating the row)
`createCalendarEventFromInvitation` (`inviteApi.ts:760-867`):
- Own ATTENDEE gets the chosen PARTSTAT. Alarms = calendar defaults when ACCEPTED/TENTATIVE, none when DECLINED (`packages/calendar/mailIntegration/invite.ts:379-428`). `Notifications:null` (default) when defaults are used.
- **X-PM-TOKEN** = lowercase hex SHA-1 of the string `UID + canonicalEmail` (`packages/calendar/attendees.ts:39-44`). The canonical email comes from `/core/v4/addresses/canonical`, or falls back to the raw address when errors are ignored (`attendees.ts:243-289`). An existing 40-character token is kept (`:206-233`).
- Keys: new random shared session key (and a calendar session key only if there is a calendar encrypted part), wrapped to the calendar primary key: `SharedKeyPacket`, `CalendarKeyPacket` (`serialize.ts:68-95`).
- **External invite** sync entry: `{Overwrite:0|1, Event:{IsOrganizer:0, Permissions:1, …parts incl. SharedKeyPacket, SharedEventContent, AttendeesEventContent, Attendees}}` (`inviteApi.ts:843-848`). `Overwrite` is 1 only when the existing row could not be decrypted (`ExtraEvent.tsx:242`).
- **Proton invite with `X-PM-SHARED-EVENT-ID`** (and `X-PM-SESSION-KEY`, the shared session key in the ICS): the client reuses that session key and sends `{SharedEventID, UID, IsOrganizer:0, …}` **without** `SharedEventContent`/`AttendeesEventContent` (server-linked). It sends only its own attendee (`inviteApi.ts:801-842`).
- Attendee statuses: the clear `Attendees` array from the attendees part, each `{Token, Status, Comment}`. Only own PARTSTAT changes.

### 2.4 RSVP on an existing row
`updatePartstatFromInvitation` (`inviteApi.ts:869-995`), orchestrated by `useInviteButtons.answerInvitation` (`applications/mail/src/app/hooks/useInviteButtons.ts:243-325`):
1. If the row is auto-added: upgrade (`PUT …/upgrade {SharedKeyPacket}`).
2. `PUT …/attendees/{id}` `{Status, UpdateTime: now}`, attendee ID by Token (`inviteApi.ts:906-920`).
3. For a series: reset the user's status on the single-edit rows to NEEDS_ACTION and drop their alarms (`getResetPartstatActions`, `packages/calendar/mailIntegration/invite.ts:1012-1049`; `inviteApi.ts:921-960`).
4. `PUT …/personal {Notifications, Color}` (alarms per the new partstat) (`inviteApi.ts:961-984`).

Order: for Proton invites, the API write comes first, then the REPLY email using the server's `UpdateTime`. For external invites, the REPLY email is sent first, and the row is written only if sending succeeded (`useInviteButtons.ts:283-321`). The calendar app sends `Comment` too (`InteractiveCalendarView.tsx:1722-1733`).

### 2.5 REPLY email
- **ICS**: `createInviteIcs(METHOD:REPLY)` (`packages/calendar/mailIntegration/invite.ts:236-347`):
  - VCALENDAR with PRODID, VERSION 2.0, METHOD:REPLY, CALSCALE:GREGORIAN, VTIMEZONEs.
  - Only one VEVENT, containing UID, DTSTART, DTEND (dropped when redundant), SEQUENCE, RECURRENCE-ID, ORGANIZER, RRULE (dropped when redundant), LOCATION, SUMMARY, COMMENT, DTSTAMP (= the answer time), EXDATE, `X-PM-PROTON-REPLY:true` (only for Proton invites, `useInviteButtons.ts:122-124`), and **a single ATTENDEE carrying only `PARTSTAT`** (no CN, no X-PM-TOKEN).
- **Message**: `useSendIcs` (`packages/calendar-settings/hooks/useSendIcs.ts:43-153`):
  - plain-text body (localised by `InviteLocale`), `MIMEType text/plain`;
  - **one attachment `invite.ics`, content-type `text/calendar; method=REPLY`**, encrypted with the sender address key and signed;
  - From = the attendee's address (the address that received the invite: `attendee.addressID`/`emailAddress`; the calendar app handles plus-aliases, `inviteActions.ts:487-490`); To = ORGANIZER;
  - subject "Re: <original subject>" (widget) or a generated "Re: Invitation for an event starting on …" (calendar app, `mailIntegration/invite.ts:487-527`);
  - `ParentID` = the invitation message ID, with `Action: 0` (REPLY) (`useSendIcs.ts:147-151`; enum at `packages/shared/lib/interfaces/message.ts:7-13`);
  - `AutoSaveContacts` disabled; `Flags: FLAG_SIGN` if mail setting Sign is on.
- **Encryption**: send preferences per recipient (`getSendPreferences` + `generatePackages`): internal recipients get Proton internal encryption; external recipients get clear or PGP depending on their keys. A REPLY throws if the organizer's send preferences have an error (`useSendIcs.ts:104-127`). No special headers beyond these API fields [source].
- Organizer-side REQUEST/CANCEL emails also embed `X-PM-SHARED-EVENT-ID` and **`X-PM-SESSION-KEY`** (the shared session key) in the ICS sent to all attendees (`inviteActions.ts:355-418`). That is how a Proton attendee can link its row to the organizer's.

### 2.6 Organizer: applying an incoming REPLY
See the table in §1.2. Call: `PUT …/attendees/{id}` `{Status, UpdateTime: ICS DTSTAMP}` (`inviteApi.ts:358-374,526-549`). The organizer may set **another participant's** status through this endpoint. It is guarded by `UpdateTime` monotonicity (`:531-533`).

---

## Q3. go-proton-api (GPA, MIT)

- **License**: MIT (`LICENSE` lines 1-4).
- **Event loop**:
  - `GetLatestEventID` → `GET /core/v4/events/latest` (`event.go:11-27`).
  - `GetEvent(id)` → `GET /core/v4/events/{id}`, following `More` up to a cap (`event.go:29-58,104-118`).
  - `NewEventStream(period, jitter, last)` polls (`event.go:60-102`).
  - `Event{EventID, Refresh, User, UserSettings, MailSettings, Messages []MessageEvent, Labels, Addresses, Notifications, UsedSpace}` (`event_types.go:9-21`).
  - `MessageEvent{EventItem{ID, Action}, Message MessageMetadata}` (`event_types.go:105-109`).
  - Bridge polls every 20 s + 20 s jitter (bridge `internal/user/user.go:56-57,241-247`) [source].
- **Metadata available without decrypting**, in GPA's `MessageMetadata` (`message_types.go:14-36`): ID, AddressID, LabelIDs, ExternalID, Subject, Sender/To/CC/BCC/ReplyTos (as `net/mail.Address`), Flags, Time, Size, Unread, IsReplied…, **NumAttachments**.
  - The real API also returns `AttachmentInfo` (map MIME type → `{inline, attachment}` counts) and `AttachmentsMetadata[{ID, Disposition, Name, MIMEType, Size}]` (WC `packages/shared/lib/interfaces/mail/Message.ts:5-17,60-95`), and `Sender.IsProton`/`IsSimpleLogin` (WC `packages/shared/lib/interfaces/Address.ts:56-65`). **GPA's struct drops all of these**: pcb would decode its own struct to filter on `text/calendar` or a `.ics` Name without fetching bodies.
  - Whether the `/core/v4/events` message payload carries `AttachmentInfo` is **UNSETTLED** (WC's type suggests the element list does) [inferred].
  - `Message` (full) adds `Header` and `ParsedHeaders` (cleartext; e.g. `X-Original-To`), the encrypted `Body`, `MIMEType`, and `Attachments[{ID, Name, Size, MIMEType, Disposition, Headers, KeyPackets, Signature}]` (`message_types.go:61-69`; `attachment_types.go:7-18`).
- **Flags (authenticity signals)** (`message_types.go:71-105`): Received 1<<0, Sent, **Internal 1<<2** (between Proton users), **E2E 1<<3**, Auto, …, Sign 1<<18, **DMARCPass 1<<23, SPFFail 1<<24, DKIMFail 1<<25, DMARCFail 1<<26**, HamManual 1<<27, **SpamAuto 1<<28, SpamManual 1<<29, PhishingAuto 1<<30, PhishingManual 1<<31**. WC also defines `FLAG_SUSPICIOUS` 1<<33 and AUTO_FORWARDER/EE 1<<34/35 (`packages/shared/lib/mail/constants.ts:3-31`), which GPA does not name (its `MessageFlag` is int64, so the bits survive). Message signature verification is not done by GPA: `Message.Decrypt` passes no verify keyring (`message_types.go:146-158`); bridge also decrypts attachments with a nil verify keyring (bridge `pkg/message/decrypt.go:46-86`).
- **Labels**: Inbox "0", AllDrafts "1", AllSent "2", **Trash "3", Spam "4"**, AllMail "5", Archive "6", Sent "7", Drafts "8", Outbox "9", Starred "10", AllScheduled "12" (`label_types.go:9-20`). Soft-deleted is a separate WC label (`HeaderExtra.tsx:53`).
- **Fetch and decrypt**:
  - `GetMessage` → `GET /mail/v4/messages/{id}` (`message.go:41-53`); `GetFullMessage` also downloads attachments (`message.go:18-39`); `GetAttachment` → `GET /mail/v4/attachments/{id}` returns the raw data packet (`attachment.go:13-23,82-100`).
  - Decrypt the body with the address keyring of `AddressID` (`Message.Decrypt`). An attachment is decrypted by prepending its base64-decoded `KeyPackets` to the data and decrypting with the address keyring (`message_build.go:94-117`).
  - A PGP/MIME message (`MIMEType multipart/mixed`) carries its parts inside the encrypted body (`message_build.go:142-163`), so its ICS shows up only after decrypting the body [source; inferred for metadata].
- **Sending**:
  - Draft flow: `CreateDraft` (`POST /mail/v4/messages`), `UploadAttachment` (multipart; the session key comes back in KeyPackets), `SendDraft` (`POST /mail/v4/messages/{id}` with `Packages`) (`message_send.go:11-87`; `attachment.go:25-80`).
  - Packages: `SendDraftReq.AddTextPackage` (Internal, Clear, PGPInline) and `AddMIMEPackage` (PGPMIME, ClearMIME; requires `multipart/mixed`) (`message_send_types.go:98-140`). Schemes: Internal 1, EncryptedOutside 2, Clear 4, PGPInline 8, PGPMIME 16, ClearMIME 32 (`:11-20`).
  - Recipient type and keys: `GetPublicKeys(email)` → `GET /core/v4/keys?Email=` (`keys.go:9-20`).
  - **No `send/direct`** (the web app's path) in GPA [source: grep].
  - carbonate sends iMIP exactly this way: text body + `invite.ics` attachment `text/calendar; charset=utf-8; method=X`; Internal scheme with detached signature for Proton users, Clear for others (carbonate `internal/calendar/invite.go:29-31,48-161`) [claim: carbonate live].
- **Scopes**: GPA exposes only `Auth.Scope string` (`manager_auth_types.go:53`) and never checks it; bridge has no scope check either [source: grep]. Whether `x-pm-appversion: Other` gets the `mail` scope is **UNSETTLED** (E03 scope list not recorded; 9100 = insufficient scope seen for calendar with another identity, E03:20). Sending mail may also be restricted for some client identities [inferred].

---

## Q4. Prior art (MIT reusable with credit; bridge GPL read only)

| | cal-gateway | carbonate | proton-bridge |
|---|---|---|---|
| Reads invitation mail | **No.** A REPLY watcher is config only; enabling it logs "NOT implemented" (`internal/config/config.go:42-55`; `cmd/cal-gateway/main.go:321-326`). Plan: IMAP poll of a local Bridge (FEATURE-MATRIX:183) | No | Generic mail sync only |
| Sends iMIP | Over **SMTP to a local Proton Bridge** (go-mail, 127.0.0.1:1025). `multipart/mixed` = `alternative[text/plain + text/calendar; method=X]` + attachment `invite.ics`; REQUEST/CANCEL/REPLY; From must equal ORGANIZER; 200 mails/day cap (`internal/invite/invite.go:1-177`; `internal/caldav/backend.go:1557-1580`) | Through the **Mail API**: CreateDraft + UploadAttachment `invite.ics` + SendDraft; REQUEST/CANCEL only, on guest-list changes only (`internal/calendar/invite.go:22-235`; ARCHITECTURE:665-703) | SMTP→API path; turns every text/calendar part into an attachment (`pkg/message/parser.go:217-244`) |
| Organizer row | Attendees card under the shared session key, `IsOrganizer:1`, `Attendees[{Token,Status:0,Comment:null}]`; **no AddedProtonAttendees** (`internal/proton/attendees.go:13-31`; `write.go:171-198,413-419`) | `IsOrganizer:1`, `AddedProtonAttendees[{Email,AddressKeyPacket}]` for new internal guests, `RemovedAttendeeAddresses` (`internal/calendar/write.go:69-95,474,500-545`) | — |
| X-PM-TOKEN | hex SHA-1(UID + canonical email), canonical email from `/core/v4/addresses/canonical` (`attendees.go:65-118`) | local canonicalisation guess, no API (`write.go:819`) | — |
| RSVP | Detects an own-PARTSTAT-only PUT → `PUT …/attendees/{id}` `{Status, UpdateTime, Comment:null}` + best-effort REPLY mail; a series gets one patch per row; one occurrence → 403; DELETE of an accepted invite → REPLY DECLINED unless `Schedule-Reply: F` (`backend.go:930,1018,1461,1653-1680`; `update.go:123-162`) | None | — |
| RFC 6638 | Announces `calendar-auto-schedule` only, never `calendar-schedule`; schedule-inbox (always empty) and schedule-outbox (VFREEBUSY only, "all free") so macOS enables "Add invitees" (`internal/server/scheduling.go:48-175`; `principalpropfind.go:75-76`); no SCHEDULE-AGENT | None | — |
| Verified live | [claim: calgw live] create + REQUEST and full update cycle (2026-07-16); "server sends NO mail itself" (FEATURE-MATRIX:245-248); RSVP status patch live, but the **REPLY only dry-run** (`internal/caldav/liversvp_test.go:15-38`) | [claim: carbonate live] "attendees, reminders, recurring events and invitations" (README:27-29) | n/a |

Nobody has implemented applying inbound REQUEST, CANCEL or REPLY from mail, SCHEDULE-AGENT, or per-occurrence iTIP.

---

## Q5. Security

What the web app checks before applying an invitation:
- It **does**:
  - refuse soft-deleted mail and bounces (`HeaderExtra.tsx:53-60`; `ExtraEvents.tsx:99-117`);
  - refuse messages with decryption errors;
  - require a UID for non-PUBLISH methods (`invite.ts:781-788`);
  - match rows only in owned personal calendars;
  - order by SEQUENCE and DTSTAMP (`invite.ts:231-279`);
  - in organizer mode, take the replying attendee **from the message Sender** (a REPLY whose sender is not an attendee is ignored) (`invite.ts:489-503`; `inviteApi.ts:491-492`);
  - on a REPLY, honour `UpdateTime` monotonicity.
- It **does not**:
  - check that the sender equals ORGANIZER for REQUEST or CANCEL;
  - look at the spam, phishing, suspicious or DMARC flags (it shows a DMARC warning banner separately, `ExtraSpamScore.tsx:38-61`, but the widget still runs);
  - skip Spam;
  - verify the message signature;
  - handle `SENT-BY` (no match in WC).

Mode is decided by `X-Original-To` vs ORGANIZER. [source: greps above]

Pitfalls for pcb (unattended processing) [inferred]:
- **Spoofed CANCEL / REQUEST**: anyone who knows a UID (and UIDs leak, e.g. in forwarded ICS) can send a CANCEL with an equal or higher SEQUENCE. The client would mark the row cancelled on open. pcb should at least require ORGANIZER == From/Sender (canonicalised), reject `PhishingAuto/Manual`, `SpamAuto/Manual`, `Suspicious`, `DMARCFail`, and messages labelled Spam or Trash. It could require `DMARCPass`, or `Internal` for Proton senders. It should treat SPF/DKIM failure as untrusted.
- **Forwarded invites**: the user is not an ATTENDEE. Proton forbids answering them [doc]. pcb should not apply updates either.
- **Delegated organizers / SENT-BY / calendar group addresses**: From ≠ ORGANIZER is legitimate for Google delegates and Outlook "on behalf of". A strict From==ORGANIZER rule refuses them. They need a SENT-BY match or a manual path.
- **REPLY spoofing**: setting any attendee's status only needs the sender address to match that attendee. Same flag gating applies.
- **Party-crasher REPLY**: ignore (the web app does).
- **X-PM-SESSION-KEY in organizer emails**: a forwarded Proton invite gives the recipient the shared session key of the event [source: inviteActions.ts:374-377]. Never trust `X-PM-*` properties from a non-Proton (`!Internal`) sender.
- **Calendar text is untrusted** (SPEC §12): summaries and descriptions from invitations must stay under `untrusted` in MCP.
- **Signatures on attendee copies**: after an attendee update, the parts are signed by the attendee's own key (§2.2). pcb's integrity marker ("a part authored by an address that is not ours", SPEC §5.3) will see the organizer's signature on auto-added rows. Who signs the parts of server auto-added rows from external organizers is **UNSETTLED**.

---

## What remains unsettled (needs a live check on the test account)

1. With `AutoImportInvite=1`, external organizer (e.g. Gmail): does a new REQUEST create a row server-side, in which calendar, with what `AddressKeyPacket`/`IsOrganizer`/signature author? Does an update with a higher SEQUENCE change the row (and reset PARTSTAT)? Does CANCEL delete the row or set STATUS:CANCELLED? Is anything applied for mail landing in Spam? For a PGP-encrypted invitation?
2. The same with `AutoImportInvite=0`: does the server still sync linked Proton-to-Proton invites (expected yes) and ignore external ones?
3. Organizer side: does an external attendee's REPLY change `Attendees[].Status` server-side, or only when the email is opened (calgw believes the latter)?
4. Proton-to-Proton: does an attendee's `PUT …/attendees/{id}` on its linked row update the organizer's row? Is `upgrade` required before that PUT?
5. Whether `x-pm-appversion: Other` has the `mail` scope (event loop, message read, attachment download, `send/direct` or draft+send). Record the scope list (`pcb-lab whoami`).
6. Whether the `/core/v4/events` message payload includes `AttachmentInfo`/`AttachmentsMetadata` and `Sender.IsProton`.
7. Whether `POST /mail/v4/messages/send/direct` works for a third-party client, or only drafts + send.
8. Whether `Overwrite:1` on create replaces an undecryptable row (the web app uses it only then).
