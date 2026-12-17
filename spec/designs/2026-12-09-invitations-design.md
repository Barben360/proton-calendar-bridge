# Invitations — design

- **Date**: 2026-12-09
- **Status**: proposed (approved in conversation 2026-12-09 by the author; reviewed by a builder check 2026-12-09, its questions settled as [call]s or by the author)
- **Decided by**: author (choices marked "author"); the rest is the agent's call, marked [call]
- **Amends, once built**: SPEC §3 ("invitations" and "invitations and RSVP" leave "Not planned"), SPEC §9 (CalDAV surface), SPEC §12 (MCP tools and grants), `spec/mapping.md` §7 (own PARTSTAT no longer ignored); recorded as decision 0025 when phase 2 is built

## 1. Intent

People who keep Proton as their calendar but use another calendar app (Thunderbird today, Apple Calendar later) or an AI agent cannot take part in meetings properly through pcb:

- an invitation they accept in Thunderbird is ignored by pcb, and the answer reverts at the next sync (`docs/thunderbird.md`, "What Proton changes");
- a meeting they organise there cannot carry attendees (`pcb:attendee-change`), and pcb never notifies anyone.

The trigger was a small-business owner who missed a client meeting because the client's "can we move it" request never reached the calendar they used. Research (§3) showed that Proton already keeps invitations and their updates in the Proton calendar on its servers. So the gap pcb can close is **answering** and **inviting** from a non-Proton calendar app or an agent. Keeping meetings up to date is mostly done already.

The author's rules for the whole feature:
- pcb gets **no button or command that acts on an event** (author). The person switches features on or off and adjusts settings. Everything else happens in the calendar app, in Proton Mail or through an agent.
- Agents get invitation tools over MCP (author).

## 2. Goals, non-goals, anti-goals

Goals:
- **Phase 0.** Settle by a live check what Proton does with invitations by itself, before building anything that depends on it.
- **Phase 1.** Invitations Proton has put in the calendar are served as invitations: the account's own answer (`PARTSTAT`), `STATUS:CANCELLED`, the organizer. A calendar app then recognises the person as an attendee. The state of Proton's own "add invitations" setting is visible in pcb.
- **Phase 2.** The person answers an invitation (accept, maybe, decline) from a calendar app or through an agent. pcb records the answer in Proton and emails the reply to the organizer from the address that received the invitation, as Proton's own apps do. Replies from external attendees to meetings the person organises reach those meetings, through Proton if it does this itself, else through pcb (phase 0 decides).
- **Phase 3.** The person organises meetings with attendees from a calendar app: invitations, updates and cancellations are sent. CalDAV scheduling (RFC 6638) lets Apple Calendar use its own Accept, Decline and "Add invitees".

Non-goals:
- Reading the mailbox to apply organizers' updates and cancellations. Proton does it on its servers (§3); this was phase 1 before the research, dropped (author, 2026-12-08).
- Changing any Proton account setting, Proton's own "add invitations to the calendar" included: pcb shows it read-only [call].
- Changing the mailbox: no label, no "mark as read", no move, no delete [call]. The only mail pcb ever writes is what it sends.
- Answering invitations forwarded from another address (Proton refuses it too), delegation (`DELEGATED-TO`), counter-proposals (`COUNTER`).
- A pcb button or command that answers, adds or removes an invitation (author).

Anti-goals (failure even if it works):
- An email sent in the person's name that they did not cause by an answer or an edit of their own: one answer sends at most one reply, retries included.
- A reply sent while the answer is not recorded, or recorded while the reply was not sent, left unreported.
- An agent answering an invitation without the person's confirmation, unless the person granted it (`unconfirmed-respond`, §6.5).
- A mail body, an address book entry or any message other than the one pcb handles being read.
- Any of SPEC §3's anti-goals: plaintext invitation data on disk unsealed, an account flagged for unusual mail traffic.

## 3. Constraints and facts

From the research of 2026-12-08 (full report: `spec/experiments/raw/2026-12-08-invitations-research.md`; Proton's WebClients, GPL-3.0, was read, never copied, per decision 0002 and CONTRIBUTING).

What Proton does:
- **Auto-add on the server.** Proton's calendar setting `AutoImportInvite` ("Add to the calendar and mark as pending") is on by default. Invitations that reach the inbox are added to the calendar as pending, and "All event updates will also be automatically reflected", cancellations included (https://proton.me/support/auto-add-invites, https://proton.me/support/add-event-from-inbox). WebClients only reads and toggles the setting, so the backend does the work [verified: live 2026-12-09, E20 15.1 and 15.2: from an external and a Proton organizer, new events, updates, a moved occurrence (a separate exception row) and cancellations, within 60 s, the inbox never opened].
- **Auto-added rows.** They carry `AddressKeyPacket` and `AddressID`: the shared session key is wrapped to the address key [broken: live 2026-12-09, see `spec/experiments/E20-invitations-live.md` 15.1 and 15.2: only a Proton organizer's rows do, until the account answers; an external organizer's rows carry a `SharedKeyPacket` and a `SharedEventID`, clear and encrypted parts, and list the organizer as an attendee]. pcb already decrypts them (`internal/proton/cards/cards.go`) and refuses to write them (`pcb:invitation`).
- **Proton-to-Proton invitations** stay linked on the server (`SharedEventID`). An attendee's status change on its own row reaches the organizer with no email [verified in part: live 2026-12-09, E20 15.2.5 and 15.5: the status reaches the other side; "no email" broken, see `spec/experiments/E20-invitations-live.md` 15.6: the web app emails a REPLY as well].
- **When the setting is off**, or the server did not act, the web app updates the row only when the email is opened. It never adds a new invitation without a click [verified: live 2026-12-09, E20 15.3: nothing added with the setting off, not on an update either, nor once it is back on; 15.4: nothing from a sender on the spam list].
- **A cancellation from the web app** rewrites the row with `STATUS:CANCELLED` and removes its alarms; it does not delete the row. Proton's servers do the same with an organizer's cancellation, SEQUENCE up [verified: live 2026-12-09, E20 15.1.6 and 15.2.6; the alarms' removal not measured, the rows had none].

How Proton's web app answers an invitation:
1. On an auto-added row, `PUT /calendar/v1/{cal}/events/{id}/upgrade` with `{SharedKeyPacket}`: the shared session key re-wrapped to the calendar's primary key [verified: live 2026-12-09, E20 15.2.5 and 15.6: after the answer the row has a `SharedKeyPacket` and no `AddressKeyPacket` or `AddressID`].
2. For an external organizer, it sends the REPLY email first. It writes the status only once the email is sent.
3. `PUT …/events/{id}/attendees/{attendeeID}` with `{Status, UpdateTime, Comment}`.
4. For a series, it resets the account's status on the exception rows.
5. `PUT …/personal` with `{Notifications, Color}`.
6. For a Proton organizer, it writes first and sends no email [broken: live 2026-12-09, see `spec/experiments/E20-invitations-live.md` 15.6: a REPLY email reached the Proton organizer's inbox].

The REPLY email:
- Sent through `POST /mail/v4/messages/send/direct`.
- A plain-text body plus an `invite.ics` attachment of type `text/calendar; method=REPLY`, with `ParentID` set to the invitation email.
- From the address that received the invitation, to the ORGANIZER.
- The ICS holds one ATTENDEE carrying only `PARTSTAT` (plus `X-PM-PROTON-REPLY:true` for a Proton organizer).
- Encryption follows the recipient's send preferences.
- `X-PM-TOKEN` = lowercase hex SHA-1 of UID + the canonical address (`/core/v4/addresses/canonical`).

What the web app checks before it applies an invitation email: the UID is in an owned calendar, the SEQUENCE/DTSTAMP order, and for a REPLY that the sender is an attendee. It checks no spam or DMARC flag and no signature. pcb acts with nobody looking, so it is stricter (§6.6).

Libraries and prior art:
- **go-proton-api** (MIT, already a dependency) has the event loop, message and attachment fetch and decrypt, drafts with send packages (Internal, Clear, PGP inline, PGP/MIME) and recipient key lookup.
  - It has no `send/direct`.
  - It drops `AttachmentInfo` and `Sender.IsProton` from message metadata.
  - Message `Flags` carry Internal, E2E, DMARCPass, SPFFail, DKIMFail, DMARCFail, Spam, Phishing and Suspicious. `LabelIDs` give Spam (`4`) and Trash (`3`).
- **Prior art (MIT)**: cal-gateway (`jmdlab/cal-gateway`) RSVPs through the attendees PUT, verified live; its REPLY email over Proton Mail Bridge SMTP was only a dry run. carbonate (`develonrails/carbonate`) sends REQUEST and CANCEL through go-proton-api drafts, a claim of live use. No project applies inbound invitation emails.

Unknowns (each settled by phase 0):
- whether a session with `x-pm-appversion: Other` has the mail scope (E03 never recorded the scope list; the lab sessions of 2026-11-12 answer it at login, §5 step 1) [answered: live 2026-12-09, E20 15.0: the mail endpoint answers 200/1000; the scopes after two-factor are still to be read];
- what the server does for an external organizer (a new REQUEST, an update, a CANCEL), with the setting on and off, and for mail in Spam or PGP-encrypted [answered: live 2026-12-09, E20 15.1, 15.3, 15.4; PGP still open];
- whether an external attendee's REPLY updates the organizer's row on the server [answered, it does: live 2026-12-09, E20 15.5];
- whether `send/direct` serves a third-party client.

Constraints:
- **Thunderbird** (E08 §5.1): when `OPTIONS` advertises `calendar-auto-schedule`, it stops sending iMIP itself and expects the server to deliver invitations, replies and cancellations (attendees marked `SCHEDULE-AGENT=CLIENT` excepted). It takes the person's address from `calendar-user-address-set` unless a mail identity is set on the calendar. Advertising it without delivering means nothing is ever sent. Without it, Thunderbird sends iMIP through its own mail identity, if there is one.
- **Repository rules**: tests that bite against the fake Proton; live checks on the test account only, one login per lab run, 60 s apart (AGENTS.md); `--json` envelope and exit codes; no secret in logs; docs and `pcb-ui` screenshots in the same pull request; never copy WebClients.

## 4. Approaches

How an answer given in a calendar app reaches the organizer (author picked A, 2026-12-08, by approving the scenarios):
- **A. pcb sends the reply through Proton's mail API, and advertises `calendar-auto-schedule` on the accounts that switch it on.** It works the same for Thunderbird, Apple Calendar (phase 3) and agents, needs no Proton Mail Bridge and no mail account in the calendar app, and matches what Proton's apps send. The costs: email-sending code in pcb, the mail scope (phase 0), and a duty to deliver once advertised.
- B. Thunderbird sends the reply through its own mail identity (Proton Mail Bridge, paid plans), and pcb only records the status. No mail code in pcb, but it works for Thunderbird with Bridge only, not for agents or Apple Calendar, and pcb cannot know whether a reply went out.
- C. pcb reads the mailbox and applies organizers' updates itself (the first phase 1). Dropped: Proton does it on its servers.

How much pcb may do unasked (author, 2026-12-08): only what the person caused. pcb applies no invitation email by itself, except external attendees' REPLYs if phase 0 shows Proton does not apply them (§6.6). New invitations reach the calendar through Proton's own setting, never through pcb. (Amended 2026-12-16 for the invitations received on a SimpleLogin alias, behind a switch that is off by default: `spec/designs/2026-12-16-alias-invitations-design.md`, decision 0027.)

## 5. Phase 0 — what Proton does by itself (experiment E20)

A live session on the test account (`spec/experiments/E20-invitations-live.md`, a `pcb-lab` probe set, `scripts/live/`). It has two counterparties (author, 2026-12-09): a second free Proton account, created only to send and receive invitations, and an external Gmail mailbox of the author's. pcb never logs into either. The author plays their side by hand, following a script in the style of `spec/HUMAN-CHECKS.md`, while the agent runs `pcb-lab` against the test account only (one login per run, AGENTS.md). Their addresses live only in the local `~/.config/pcb-live/`. The report calls them "the Proton organizer" and "the external organizer" and never writes an address, a Proton ID or a message ID of theirs. Steps, each recording the rows pcb's feed sees and their parts:

1. Mail scope with `Other`: the scope list of the session (`/core/v4/auth/scopes` or the login response), a `GET /mail/v4/messages?Limit=1`, a `GET /core/v4/events/latest` with message events. Record whether message metadata carries `AttachmentInfo` and `Sender.IsProton`. **Already answered at login**: the `Other` lab session of 2026-11-12 was granted the `mail` scope on the free test account (E20 "Existing evidence"). Only the endpoints' answers and the metadata fields are left to `pcb-lab probe mail-access`. E20's own session read a login-time scope list without `mail` (`self, parent, user, twofactor`, read before the two-factor step) while `GET /mail/v4/messages` answered 200/1000, with `AttachmentInfo` and `Sender.IsProton` present and no `Messages` key in the core event read [verified: live 2026-12-09, E20 15.0]; the scopes after two-factor are to be read before phase 2.
2. Setting on (the default), external organizer: a new REQUEST, an update with a higher SEQUENCE, an update to one occurrence, a CANCEL. For each: is a row created or changed without opening the email, which keys and parts does it have, is a cancelled row deleted or `STATUS:CANCELLED`, is the account's PARTSTAT reset on a higher SEQUENCE. [verified: live 2026-12-09, E20 15.1: created and changed server-side, kept as `STATUS:CANCELLED`, the answer reset to needs-action by the organizer's update.]
3. The same with a Proton organizer (linked rows).
4. Setting off: a new REQUEST and an update.
5. An invitation delivered to Spam, and a PGP-encrypted one from the external mailbox. [verified: live 2026-12-09, E20 15.4: a sender on the spam list gets nothing added; PGP not measurable with these counterparties.]
6. The test account organises (created in the Proton web app) and the external attendee replies: does the organizer's row get the attendee's status without opening the email? [verified: live 2026-12-09, E20 15.5: yes, from both counterparties.]
7. *Moved to phase 2a's live check* (issue https://github.com/Barben360/proton-calendar-bridge/issues/119, not E20): RSVP by pcb-lab on an auto-added row: `upgrade`, then the attendees PUT, then a draft-and-send REPLY to the external organizer and, separately, a `send/direct` one. Does the organizer receive a valid reply (Thunderbird and Gmail render it)? Does the web app show the answer? After the draft's send, does `GET /mail/v4/messages/{draftID}` show it sent (the Sent label), so that a timed-out send can be resolved (§6.4)? It writes to the test account and sends email, which is the code phase 2a builds; E20 only reads. The §6.4 choice of transport waits for that check, not for phase 0.
8. The same answer given in the Proton web app to a Proton organizer: does the web app also send a REPLY email (`X-PM-PROTON-REPLY:true`)? The research contradicts itself on this (its §2.4 against its fact 3), so read WebClients again and watch the organizer's inbox. [verified: live 2026-12-09, E20 15.6: it does send one.]
9. `Overwrite:1` on the sync call: what it does to an auto-added row (read in WebClients, never measured).
10. Alarms on an invitation row through `PUT …/personal`: written without touching the organizer's parts, and kept across an organizer update. [broken: live 2026-12-09, see `spec/experiments/E20-invitations-live.md` 15.7: written without touching the parts, but lost on the organizer's next update.]

The results set phase 1's list of fixes, the mail transport in phase 2, and whether pcb ingests REPLYs (§6.6).

**Gate after phase 0** [call]: the E20 report goes to the author before 1a or 2a starts. Two outcomes stop the plan until the author decides:
- no mail scope for `Other` (decision 0011's fallback to an official identity, 0008, is the author's call). The test account is on the free plan: if it has the scope, paid plans are assumed to have it too; if it lacks it, the author also decides whether to check a paid plan before concluding;
- Proton's servers do not add or update invitations from external organizers. That contradicts the premise that dropped approach C (§4).

**Passed** [verified: live 2026-12-09, E20 Results]: the mail endpoint answers the `Other` session (the gate passes on the endpoint, the controller's ruling; the scopes after two-factor are read before phase 2), and Proton adds and updates invitations from external organizers. Its findings (E20 F1 to F3: alarms lost on an organizer's update, the scopes after two-factor, the key-packet pin against the upgrade) go to the author as issues to open.

## 6. Phases 1 and 2 — design

### 6.1 Phase 1: serve invitations as invitations

- The principal gets `C:calendar-user-address-set` with the account's addresses (`mailto:`, primary first), so a client knows which ATTENDEE is the person [call: served whether or not scheduling is on, since it changes nothing in Thunderbird without `calendar-auto-schedule`, E08 §5].
- `PARTSTAT` of the account's own attendee comes from the row's attendee statuses, as today (`spec/mapping.md` §5): checked to read `NEEDS-ACTION` on a pending auto-added invitation. `STATUS:CANCELLED` served as stored [verified: live 2026-12-09, E20 15.1 and 15.2, both row shapes]. A cancelled event is free in `free-busy-query` already (decision 0024) and in the MCP `free_busy` tool (to check).
- The MCP event view marks an invitation (organizer not one of the account's addresses, with attendees: the rule below) with the account's answer (`invitation: {organizer, answer}`); `events_list` can filter on unanswered invitations [call].
- Proton's `AutoImportInvite` is read with the calendar settings (`GET /calendar/v1/user-settings`; `GET /settings/calendar` until Proton dropped it, 404 seen live 2026-12-16), with the 10-minute settings refresh of `pcb serve` (`settingsRefresh` in `internal/service/serve.go`) and shown read-only in `pcb account list --json` (`proton_adds_invitations: true|false|null`) and in `pcb-ui` (§7). [verified: live 2026-12-09, E20 15.0 and 15.3: `AutoImportInvite` read 1, 0, 1 as the author toggled it.]
- **An invitation is any row whose ORGANIZER is not one of the account's addresses and that has attendees**, whatever its key packets and whatever the switch [call; verified: live 2026-12-09, E20 15.1: an external organizer's rows never carry an `AddressKeyPacket`, so this rule is what catches them]. A foreign ORGANIZER without any ATTENDEE is not one: an `.ics` imported from a ticketing or booking site names a `noreply@` organizer and stays editable and deletable. The writes and the MCP view share this one rule (`spec/mapping.md` §8). Today the refusal is keyed on `AddressKeyPacket` (`internal/service/writeplan.go`), so an invitation already answered in Proton's web app (an upgraded row) can be edited like an event of one's own. From phase 1, as in Proton's apps, only the alarms of an invitation can change. With the switch on, the account's own answer can change too (§6.3). Any other change is 403 `pcb:invitation`. This is a behaviour change with its own tests and a line in `docs/thunderbird.md`.
- **Alarms on an invitation** go through `PUT …/personal` (Proton's own way), never through the sync call: pcb never re-signs the organizer's parts [call; verified: live 2026-12-09, E20 15.7: 200/1000, parts and key packets untouched]. They do not survive the organizer's next update [broken: live 2026-12-09, see `spec/experiments/E20-invitations-live.md` 15.7, finding F1: the author decides].
- **Differences in what a client sends** to an invitation are ignored and not stored. Thunderbird bumps `X-MOZ-GENERATION`, changes `DTSTAMP` and `LAST-MODIFIED`, and adds other `X-MOZ-*` lines and, on a decline, a `CREATED` [verified: live 2026-12-13, E21 16.5]. Only `PARTSTAT` (§6.3) and the VALARMs count. The consequence: Thunderbird's `X-MOZ-LASTACK` is not kept on an invitation, so an alarm dismissed in Thunderbird may show again after the next sync. It goes in `spec/OPEN.md` and `docs/thunderbird.md` [call: storing it would need a write to the organizer's parts].
- What phase 0 finds served wrong is fixed here: one issue per finding, opened from the phase 0 report.

### 6.2 Phase 2: the switch

- A per-account switch **answers**, stored in the account's state like the CalDAV and MCP switches (`store.State`), **off by default** [call: it sends email in the person's name]. CLI `pcb account answers on|off`, shown in `pcb account list`. ctl `PUT /v2/accounts/{id}/answers`, additive. pcb-ui §7.
- Turning it on needs the mail scope. Without it the command fails, exit 10, "Proton does not let pcb send email for this account", and the switch stays off.
- While it is on, CalDAV answers `OPTIONS` on that account's resources with `calendar-auto-schedule` in the `DAV` header. While it is off, the account's own PARTSTAT edits are ignored as today, and §6.1's rule applies.
- **Meetings the account organises keep their emails** [call]. Once `calendar-auto-schedule` is advertised, Thunderbird stops sending iMIP for every event, including updates and cancellations of meetings the person organises (E08 §5.1). Until phase 3's **invites** switch is on, pcb serves every ATTENDEE of an event the account organises with `SCHEDULE-AGENT=CLIENT`. This is added at render time, like `PARTSTAT`, and not stored. Thunderbird then keeps emailing those attendees itself, through its own mail identity, exactly as today. The 2f live check confirms it, and also that Thunderbird does not write the parameter back as an attendee change (§7's ATTENDEE parameter edits are ignored already) [not run: live 2026-12-13, E21 F3: it needs a meeting with attendees, which pcb refuses until phase 3; moved to phase 3's live check, unit tests cover the served parameter].
- Turning it off stops sending at once. A reply already in flight finishes (§6.4).

### 6.3 Phase 2: answering from a calendar app

A CalDAV PUT on an invitation row (organizer not one of the account's addresses), switch on:
- **The only changes allowed are the account's own attendee's `PARTSTAT`** (`ACCEPTED`, `TENTATIVE`, `DECLINED`) and the alarms (`PUT …/personal`, §6.1). The client's other differences are ignored (§6.1), and any other change answers 403 `pcb:invitation` with its reason. A PUT that changes nothing answers 204 with no call, as today. With an answer, the client's alarms are written as sent, the client being in charge of them [call].
- **An occurrence answer** (a new exception carrying `RECURRENCE-ID` whose only difference is the PARTSTAT): refused 403 `pcb:invitation-occurrence` in phase 2 [call: Proton's web app skips occurrence replies too; revisit with phase 3].
- **The effect, in Proton's order:**
  1. `upgrade` (auto-added row only).
  2. The REPLY email (external organizer only; §6.4).
  3. The attendees PUT (`Status`, `UpdateTime` = now, no comment).
  4. For a series, reset the account's status on the exception rows.
  5. Re-read the row and patch the cache (read-your-writes, SPEC §8).
- **The answer to the client:**
  - 204 when all steps succeed.
  - 502 with `pcb:reply-not-sent` when the email failed: nothing is recorded, and the client keeps its edit and retries (offline support) or shows the error.
  - 204 when the email went out but the status write failed: the status write is retried in the background (§6.4), with an alert until it succeeds [call: the reply cannot be unsent, so the client is told it worked and the alert carries the gap].
  - When the send timed out after leaving: pcb resolves the outcome at once through the draft's ID (§6.4), then answers as one of the cases above. If it still cannot tell, it answers 504 `pcb:reply-outcome-unknown`, writes nothing, and keeps resolving in the background.
- **A new answer while an earlier one is still in flight** (outcome being resolved, or status write retried) waits for that one to settle, then goes through the same steps: one reply per answer, in order [call]. A new answer equal to the one in flight sends nothing more.
- **An invitation its organizer cancelled** (`STATUS:CANCELLED`) is not answered: refused 403 `pcb:invitation`, from a calendar app and from the MCP tool alike [call, after live 2026-12-13, E21 16.4: pcb had sent a REPLY to a cancelled event; Proton's web app offers no answer there]. Its alarms can still change.
- **Deleting an invitation** from the calendar app stays refused (`pcb:invitation`) [call: Proton keeps a declined invitation shown as crossed out and has no "remove"; declining is the answer]. Replaced 2026-12-17 by `spec/decisions/0028-delete-invitations.md`: it is deleted, and declined first when still to come.
- **Thunderbird's attendee-side flow** (accept in the invitation bar, with `calendar-auto-schedule`) produces exactly this PUT; checked in phase 2's live step. What Thunderbird sends when the user picks "Do not send a response" is checked live too. If it is a PUT with `SCHEDULE-AGENT=CLIENT` on the account's attendee, pcb records the status and sends no email [broken: live 2026-12-13, E21 16.4.3, F1: Thunderbird sends the same PUT as with a response (its response mode NONE only skips its own iMIP message), so pcb sends the REPLY; another app's `SCHEDULE-AGENT=CLIENT` is still honoured]. The accept and tentative from the invitation bar [verified: live 2026-12-13, E21 16.4.1, 16.4.2], and the decline once `CREATED` is ignored [verified: live 2026-12-13, E21 16.5].

### 6.4 Phase 2: sending mail

- A new package `internal/proton/mail` (go-proton-api types where they fit, pcb's own `internal/proton/api` client for the calls go-proton-api lacks) [call]. It handles:
  - the recipient's keys: Internal for Proton addresses, PGP when `/core/v4/keys` returns a key for the address (WKD included), Clear otherwise;
  - the MIME of a REPLY: a plain-text part in the person's words ("alice@proton.me has accepted: Kick-off, Mon 9 Dec 09:00") and `invite.ics` as `text/calendar; method=REPLY; charset=utf-8`;
  - the transport chosen by phase 2a's live check (§5 step 7).
- **No address book** [call]: per-contact settings an external organizer may have in the person's Proton contacts (a pinned key, "encrypt", "sign", a PGP scheme) are not read. A reply may then go unencrypted where Proton's own app would have encrypted it, for an organizer with a key pinned only in the contacts. `docs/security.md` says so. Most external organizers have no PGP key, so their replies go Clear in Proton's app too.
- **Transport: drafts, then send**, preferred over `send/direct` [call, unless E20 shows drafts fail for a third-party client]. The draft's ID lets pcb resolve a send that timed out: `GET /mail/v4/messages/{draftID}` reads that one message's metadata, the one pcb wrote, and tells whether it is sent.
- **ParentID** links the reply to the invitation email when pcb can find it: a message search by the UID's subject is not reliable. So the first version sends without ParentID, unless phase 0 finds a cheap exact lookup (e.g. a `Message-ID` from the invitation's ICS or headers) [call].
- **Exactly once.** Before any call, each answer gets an intent record in the account's sealed store: UID, recurrence, PARTSTAT, the draft's ID once created, and the step reached. A restart resumes from the step reached and never re-sends an email marked sent. Outcomes:
  - A send whose outcome is unknown is resolved through the draft's ID, retried with the status write's backoff.
  - Sent: the status write follows.
  - Not sent: the draft is deleted, and the answer is dropped with an activity entry `reply not sent` [call: pcb never re-sends on its own; the client or agent answers again].
  - Never re-sent automatically.
- **Retries** of the status write and of the resolution: backoff 30 s, 2 min, 10 min, then every hour.
- **How the alerts end** [call]. `answer-not-recorded` (a warning, an error after 24 h) and `answer-outcome-unknown` (an error) are computed from the intent records, like every alert (`internal/ctl/alerts.go`). They clear by themselves when any of these happens:
  - the write or the resolution succeeds;
  - a newer answer to the same invitation settles;
  - the event ends (its last occurrence is past);
  - the invitation's row disappears;
  - the switch is turned off.

  Turning the switch off drops the pending records, each with an activity entry, so it is the one way to stop a retry, with no command acting on an event. No alert stays forever.
- **Rate.** At most 20 replies an hour per account; beyond that the PUT answers 429 with `Retry-After` [call: a person never answers that fast; a looping client or agent does].

### 6.5 Phase 2: MCP

- `invitations_list` (needs `read`): the account's invitations from the calendar (no mail read), each with its event, organizer, the account's answer, and whether it is unanswered. By default upcoming and unanswered first.
- `invitation_respond` (needs the new capability `respond`): `event_id`, `answer` (`accepted`, `tentative`, `declined`), optional `comment`. It runs §6.3's effect.
  - It asks the person to confirm through form elicitation, as `event_delete` does, naming the event, the organizer and the answer.
  - A client that cannot ask is refused, unless the token has `unconfirmed-respond`, which includes `respond`.
  - It is refused when the account's switch is off ("answering invitations is off for this account: `pcb account answers on`") or MCP is read-only.
  - `comment` goes in the attendees PUT and as the REPLY's `COMMENT`.
  - Alarms, which the tool does not take, follow Proton's own rule [call]: the calendar's default alarms on accept or tentative, none on decline (`PUT …/personal`) [verified: live 2026-12-12 and 2026-12-13, E21 16.1.6 and 16.5: `Notifications` read back `null` after an accept, the default alarm served; `[]` after a decline].
- The `full` profile includes `respond`, not `unconfirmed-respond` [call, as `delete`]. Tokens created before keep working without `respond`.

### 6.6 Phase 2, conditional: replies from external attendees

Only if phase 0 step 6 shows Proton does not apply them. **Not needed** [verified: live 2026-12-09, E20 15.5: both counterparties' answers reached the account's organizer row on the server, inbox never opened]. The design below stays as the record. pcb reads the mailbox for this one case:
- It follows message events (the core event loop, as Proton Mail Bridge does), at the sync's pace. It considers only messages with a calendar attachment, from message metadata (`AttachmentInfo` if phase 0 finds it, else `NumAttachments` > 0 plus the attachment list of `GET /mail/v4/messages/{id}` metadata, without bodies).
- It decrypts only a `text/calendar` attachment, never the body. Applied when every check passes:
  - `METHOD:REPLY`;
  - the UID is an event the account organises in one of its calendars;
  - the sender address equals the ATTENDEE that replies;
  - the message is not labelled Spam or Trash;
  - its flags carry no Spam, Phishing, Suspicious or DMARCFail;
  - DTSTAMP is newer than the stored `UpdateTime`;
  - not a Proton-to-Proton reply (`X-PM-PROTON-REPLY`, which the server handles).
- The effect: the attendees PUT of that attendee (`Status`, `UpdateTime` = DTSTAMP).
- Each decision (applied, or ignored with its reason) goes in the activity list (§7.3). Nothing about other messages is stored.
- It is part of the **answers** switch: off, pcb reads no mail at all [call: one switch, so that "reads no mail" stays simple to state].

### 6.7 Tests

Against the fake Proton (`internal/proton/protontest`): new routes for `upgrade`, attendees PUT, calendar settings, scopes, message events and metadata, attachments, sending (recording what would be sent), with fault injection (send fails, send times out, status write fails). Each refusal in §6.3 and §6.5 has its test. The exactly-once rule has a restart test at each step. Thunderbird and Gmail rendering are live checks (`spec/HUMAN-CHECKS.md`, new step), on the test account and its counterparties.

## 7. pcb-ui

### 7.1 Where

A new **Invitations** block in the account pane, between **Adapters** and **CalDAV connection** (mockup approved 2026-12-08, `docs/assets/ui/` screenshots refreshed in each phase's pull request).

```
INVITATIONS
┌───────────────────────────────────────────────────────────────┐
│ Proton adds invitations to your calendar          On (Proton) │
│ Proton's own setting: invitations and their updates reach     │
│ your calendar without you opening the email. Change it in     │
│ Proton Mail's settings.                                       │
├───────────────────────────────────────────────────────────────┤
│ Answer invitations from my calendar apps               ( o)   │
│ Your accept, maybe or decline in your calendar app, or        │
│ through an agent, is emailed to the organizer from            │
│ alice@proton.me.                                              │
├───────────────────────────────────────────────────────────────┤
│ RECENT ACTIVITY                                               │
│ today 09:12  Kick-off: "accepted" sent to bob@partner.org     │
│ Mon 14:03    Demo: reply not sent (Proton refused it), not    │
│              recorded                                         │
└───────────────────────────────────────────────────────────────┘
```

### 7.2 Rows

- **Proton adds invitations to your calendar** (phase 1): a read-only value, `On (Proton)`, `Off (Proton)` or `Unknown` (not read yet). When off, the sub-line reads: "Invitations reach your calendar only once you answer them in Proton Mail." No link and no toggle (§2).
- **Answer invitations from my calendar apps** (phase 2): the **answers** switch.
  - Disabled with its reason when the account is signed out, or when Proton gives no mail scope ("Proton does not let pcb send email for this account").
  - Turning it on asks nothing more [call: the sub-line says it, as the CalDAV switch does].
  - Hidden until phase 2 is built [call: no switch for a feature that does nothing yet].
- **Send invitations from my calendar apps** (phase 3): a second switch, **invites**, designed with phase 3, hidden until then.

### 7.3 Activity and alerts

- **Recent activity** (phase 2): the last 10 entries of the account, newest first, read-only, from the activity log kept in the account's sealed store (the last 100 entries) [call]. Each entry has a time, the event's title, what happened and the counterparty. Entries are:
  - replies sent;
  - replies refused (with the reason);
  - replies whose outcome is unknown;
  - status writes pending or retried;
  - with §6.6, attendee replies applied or ignored (with the reason).
- The block shows only while the switch is on, or while entries exist. `pcb account answers --json` gives the same entries (`activity`), for scripts [call: reading activity is not acting on an event].
- **Alerts** (the existing per-account alerts, with their fix text and desktop notification):
  - `answer-outcome-unknown`: an error that names the event and says pcb is checking whether the reply left (Proton Mail's Sent folder shows it too);
  - `answer-not-recorded`: a warning that turns into an error after 24 h, saying the reply was sent and the status will be written again;
  - how they end: §6.4;
  - `mail-scope-missing`: an error while the switch is on and Proton stops granting the scope.
  - A successful reply sends no notification [call: the person just did it].
- **Tray**: no change, beyond the existing "needs attention" state for an error alert.

## 8. Phase 3 — inviting from a calendar app (outline; its own design when phase 2 is built)

- The switch **invites** (off by default; CLI `pcb account invites on|off`; pcb-ui row §7.2). It lifts `pcb:attendee-change` for events the account organises.
- Proton attendees are added the way Proton's web app adds them (`AddedProtonAttendees` with the shared key wrapped to their address key, `RemovedAttendeeAddresses`); the server keeps their copies in sync. External attendees get REQUEST and CANCEL emails (iMIP), with SEQUENCE bumped on every change that matters to them.
- RFC 6638: `schedule-inbox-URL` and `schedule-outbox-URL` on the principal, `SCHEDULE-AGENT` and `SCHEDULE-STATUS` handled, and free-busy through the outbox answered from the account's own calendars. Apple Calendar's Accept and Decline then go through §6.3.
- Apple Calendar becomes a tested client: a live check on macOS (pcb on macOS is untested today, `docs/install.md`).
- Open for its design: what Proton puts in organizer emails (`X-PM-SESSION-KEY` embeds the shared session key, even to external recipients), how a move of one occurrence is announced, and what happens to the attendees when an organised event is deleted from the calendar app.

## 9. Epic and issues

Epic https://github.com/Barben360/proton-calendar-bridge/issues/115, with these sub-issues, in this order:

| # | Issue | Title | Depends on |
|---|---|---|---|
| 0 | https://github.com/Barben360/proton-calendar-bridge/issues/116 | 🧪 Settle what Proton does with invitations by itself (E20, live) | — |
| 1a | https://github.com/Barben360/proton-calendar-bridge/issues/117 | ✨ Serve invitations as invitations: calendar-user-address-set, the account's answer, cancelled events, only alarms editable, MCP view | 0 |
| 1b | https://github.com/Barben360/proton-calendar-bridge/issues/118 | ✨ Show Proton's "add invitations to the calendar" setting in pcb-ui and the CLI | — |
| 2a | https://github.com/Barben360/proton-calendar-bridge/issues/119 | ✨ Send email through Proton (`internal/proton/mail`), exactly once | 0 |
| 2b | https://github.com/Barben360/proton-calendar-bridge/issues/120 | ✨ Answer invitations from CalDAV clients (the answers switch, calendar-auto-schedule, §6.3) | 1a, 2a |
| 2c | https://github.com/Barben360/proton-calendar-bridge/issues/121 | ✨ The answers switch, activity and alerts in pcb-ui and the CLI | 2b |
| 2d | https://github.com/Barben360/proton-calendar-bridge/issues/122 | ✨ MCP `invitations_list` and `invitation_respond`, capabilities `respond` and `unconfirmed-respond` | 2b |
| 2e | https://github.com/Barben360/proton-calendar-bridge/issues/123 | ✨ Apply external attendees' replies to meetings the account organises (only if E20 says Proton does not) | 0, 2b |
| 2f | https://github.com/Barben360/proton-calendar-bridge/issues/124 | 🧪 Live check of answering (Thunderbird, Gmail as organizer, a Proton organizer) and decision 0025 | 2b–2e |
| 3a | https://github.com/Barben360/proton-calendar-bridge/issues/125 | 📝 Design inviting from calendar apps and CalDAV scheduling (RFC 6638) | 2f |
| 3b | https://github.com/Barben360/proton-calendar-bridge/issues/126 | ✨ Invite Proton and external attendees from CalDAV clients (the invites switch) | 3a |
| 3c | https://github.com/Barben360/proton-calendar-bridge/issues/127 | ✨ CalDAV scheduling (RFC 6638) and Apple Calendar as a tested client | 3a |

## 10. Left to the builder

- Package and type names, except `internal/proton/mail` and the switch names `answers` and `invites`.
- The exact activity entry wording, within §7.3's contents.
- Which E20 steps are a `pcb-lab` probe and which are manual web-app steps.
- The ctl and `--json` field names, following the existing `caldav` and `mcp_mode` ones.

## 11. Documents to update (with each phase's pull request)

- Phase 1: `docs/thunderbird.md` (invitations shown as invitations), `docs/agents.md` (invitation view), `docs/desktop.md` (the Proton setting row), `docs/commands.md`.
- Phase 2: the same pages, plus `docs/security.md` (pcb sends email, reads only reply emails if §6.6 is built, never changes the mailbox), `docs/troubleshooting.md` (the new alerts), README (what pcb does), SPEC §3, §9, §12, `spec/mapping.md` §7, decision 0025, `spec/OPEN.md`.
- Phase 3: its own design lists them.
