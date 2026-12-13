# E21 — Answer transport (live)

Phase 2a of the invitations design (`spec/designs/2026-12-09-invitations-design.md`, §5 step 7 and §6.4; plan `spec/plans/2026-12-09-invitations-phase2.md`, Task 2 step 6; issue https://github.com/Barben360/proton-calendar-bridge/issues/119). Decides the transport of pcb's REPLY emails (Task 4).

## Question

When pcb answers an invitation for the account, in the design's order (the upgrade of an auto-added row, the REPLY email, then the attendee status):

- Does a REPLY sent by a draft (`POST /mail/v4/messages`, `POST /mail/v4/attachments` with `invite.ics`, `POST /mail/v4/messages/{id}`) reach the organizer, and does their calendar read it as an answer?
- Does `POST /mail/v4/messages/send/direct` serve a third-party client (`x-pm-appversion: Other`)?
- After a draft's send, does `GET /mail/v4/messages/{draftID}` read it sent (flag or Sent label), so that a send that timed out can be resolved (§6.4)?
- Does the organizer's calendar show the account's status, and does the row read back upgraded and answered?

## Current conclusion

**Drafts carry pcb's REPLY; `send/direct` does not serve it as built.** Measured live 2026-12-10 on the test account, external organizer (Google Calendar), no new login:

- By draft, the REPLY (clear scheme: the organizer has no published key) was sent (200/1000), the draft then read `sent`, the attendee status PUT answered 200/1000 and the row read back with the account's status 3. The organizer's calendar showed the account as accepted within a minute. Gmail applied the REPLY to the event; the message itself is not listed by a Gmail search.
- `send/direct` in the shape the probe builds was refused 400/2060 "Invalid PGP packets"; as the design's order requires, the attendee status was then not written (`skipped`). pcb's sends use drafts (Task 4), so `send/direct` is not pursued.
- A Proton organizer's invitation, measured 2026-12-11 (run 3): the upgrade with pcb's rewrapped session key answered 200/1000, the REPLY went out by draft in the internal scheme (end-to-end encrypted) and the draft read `sent`, the attendee status PUT answered 200/1000. The row read back with a `SharedKeyPacket` instead of its `AddressKeyPacket` and `AddressID`, and the account's status 3. The organizer's calendar showed the account as accepted, and exactly one email arrived (read by the author). How Proton renders that email beyond its subject was not recorded (End to end below: the subjects read `Accepted: <title>`, `Tentatively accepted: <title>`, `Declined: <title>`).
- **End to end, pcb as built** (2026-12-12 and 2026-12-13, HUMAN-CHECKS step 16, section "End to end" below): answering through MCP and through Thunderbird works with the Proton organizer. Each answer sent exactly one email, Proton added none of its own, and a repeat, a refusal or a declined confirmation sent nothing. Four findings: Thunderbird's "Do not send a response" still sends the reply, which pcb cannot tell apart (F1, a Thunderbird limit, documented); a cancelled invitation was answered (F2, fixed); the plan's check of an organised meeting needs phase 3 (F3); Thunderbird's decline carries a `CREATED` line pcb refused (F4, fixed).
- **End to end with an external organizer** (2026-12-13, Google Calendar, section "Google organizer" below): an answer through MCP, a change through a CalDAV save shaped like Thunderbird's (with its `CREATED` line) and a decline through MCP each reached Google, whose guest list showed accepted, maybe, then declined within 6 to 7 seconds of pcb's reply; a repeated answer sent nothing.
- Not measured: a PGP/MIME recipient (an external organizer with a published key); Thunderbird itself answering a Google invitation (the CalDAV save stood in for it).

## Method

`pcb-lab probe invitation-rsvp --calendar ID --event ID --answer accepted|tentative|declined --transport drafts|direct --yes` resumes the saved session (no login), unlocks the keys in memory with `PCB_LAB_PASSWORD` (as `write-matrix`: the locked scope by an SRP proof on the session when Proton asks for it), then:

1. reads the row and opens its card: the organizer, the account's attendee row (by `X-PM-TOKEN`), the event;
2. on an auto-added row (an `AddressKeyPacket`), `PUT …/events/{id}/upgrade` with the shared key re-wrapped to the calendar key; any other row: skipped;
3. looks up the organizer's keys (`GET /core/v4/keys?Email=`: internal, PGP/MIME with a published key, else clear) and sends the REPLY (`internal/proton/mail`): a text body and `invite.ics` (`text/calendar; method=REPLY; charset=utf-8`), by a draft or by `send/direct`; for a draft, reads its state right after (`draft_state_after`);
4. only once the REPLY left, `PUT …/events/{id}/attendees/{attendeeID}` with `{Status, UpdateTime}`;
5. reads the row back (`row_after`: key packets, attendee statuses).

It prints each step's HTTP status and Proton code. `--record-dir` keeps one file per step with the status, the code, the scheme, the transport and the row's facts: no address, subject, calendar, event, attendee or message ID.

Tested offline against the fake (`internal/proton/protontest/mail.go`): `internal/proton/mail/calls_test.go`, `internal/lab/probe/rsvp_test.go`, `cmd/pcb-lab/main_test.go`.

Shapes the fake assumes, which this run confirms or corrects:

- `GET /mail/v4/settings` answers 403/9101 when the session may not use mail.
- `GET /core/v4/keys` for an external address with a published key answers `RecipientType` 2 with the key in `Keys`.
- A draft is `{Message: {Subject, Sender, ToList, CCList, BCCList, Body, MIMEType: text/plain}}`, without `ParentID` or `Action`.
- `send/direct` takes `{Message, AttachmentKeys, AutoSaveContacts: 0, Packages}`: `Message` is a draft template plus `Attachments [{Filename, MIMEType, Contents, KeyPackets, Signature}]` (base64), `AttachmentKeys` their session keys `[{Key, Algorithm}]` in that order, and a package names the attachment by its index (`"0"`) where a draft's names it by ID.
- A second send of a draft already sent is refused (422).
- `GET /mail/v4/messages/{id}` of a deleted message answers 422/2501 (or 404).
- A clear REPLY is sent unsigned.

## Results

| Run | Answer | Transport | Scheme | `upgrade` | `reply` | `draft_state_after` | `attendee_put` | Row after | Organizer's calendar |
|---|---|---|---|---|---|---|---|---|---|
| 1 | accepted | drafts | clear | skipped (no `AddressKeyPacket`) | 200/1000 | sent | 200/1000 | statuses [3, 3], same key packets and parts | the account accepted |
| 2 | tentative (same row) | direct | clear | skipped | 400/2060 "Invalid PGP packets" | (n/a) | skipped: reply not sent | unchanged, [3, 3] | unchanged, accepted |
| 3 | accepted, Proton organizer | drafts | internal | 200/1000 | 200/1000 | sent | 200/1000 | upgraded: shared key packet, no address key packet or address ID; statuses [3]; same parts | the account accepted; one email |

Delivery of the organizer's invitations was unreliable on this run, which is outside pcb: of two invitations created in Google Calendar, neither was added by Proton within 30 minutes. One was added about 2 minutes after the organizer moved it (Google re-sent it), and the other was still missing 8 hours later, after the same move. E20 had seen every invitation added within a minute. Run 2 therefore answers the row of run 1 again.

## End to end (HUMAN-CHECKS step 16)

pcb as built (phase 2 on `feat/invitations`, then with the fixes below), answering through its MCP tool and through Thunderbird, on the test account, 2026-12-12 and 2026-12-13. All times UTC. Rows by hashed UID (12 hex, as `pcb-lab probe invitation-rows` prints it), counterparties by role: "the Proton organizer" (the author's second Proton account, played by the author in its web app), "the external organizer" (the author's Google account, played by the agent through a Google Calendar connector), "the test account". Attendee statuses are Proton's codes: `0` needs-action, `1` tentative, `2` declined, `3` accepted. `notifications` is the row's `Notifications` as read back: `null` means the calendar's default alarms. The email counts are the author's reading of the Proton organizer's inbox (titles only, no address).

### The run

- **16.0.** One `pcb` session, the pcb-lab session `lab/e20` of step 15 reused. The login ledger holds three entries for it: the first met a CAPTCHA that expired, the second a CAPTCHA the author solved, and its resume completed (`ready`). The `--extra-login` reason was chosen by the agent at the author's word. `pcb serve` listened on a loopback port other than 1080 (the author's own pcb holds 1080). The MCP driver was a script of the agent's, not committed, speaking JSON-RPC over stdio to `pcb mcp --allow read,respond`.
- **The PUT capture (16.5).** To read why Thunderbird's decline was refused, the agent restarted `pcb serve` on another loopback port at 17:41 on 2026-12-13 and put a local recording proxy on the port Thunderbird used. It logged the bodies of writes to a 0600 file in the run's scratch directory, deleted at 16.6. No body is kept or quoted here. pcb was restarted at 20:31 with the build holding the F4 fix (answers on, OPTIONS `1`).
- **Clean-up (16.6), about 20:55 on 2026-12-13.** The author deleted every `pcb-e21` event in the Proton organizer's and the test account's Proton Calendar and removed Thunderbird's calendar; the agent deleted the external organizer's four `pcb-e21` events through the connector, without notifying, at the author's word. A scan of the 400 served events found no `pcb-e21` event and no other test event left. Answers off (OPTIONS `0`), `pcb serve` and the proxy stopped, the listen port restored, both CalDAV clients removed, `pcb logout` revoked the session, the scratch directory removed. The pcb-lab session `lab/e20` stays until this write-up; then the author revokes it in the web app (Security, Sessions).

### 16.1 The external organizer, then the Proton organizer

- 2026-12-12 14:04:02: the external organizer created `pcb-e21 ext 1` inviting the test account. No row after 13.5 minutes. Moved by 30 minutes at 14:17:56, so that Google sends it again; `pcb-e21 ext series` created at 14:18:05. Neither was added.
- 17:15: `pcb-lab probe mail-folders` (added for this run, commit `Add pcb-lab probes for the mail folders and the alarms read back`): the day's three Google invitation emails were in the test account's inbox, unread, not in spam; Proton had added none to the calendar. The author checked the test account's Settings (Filters, and Calendar's "Add to calendar and mark as pending"): as expected. Updates to rows Proton had added before still applied.
- **Finding about Proton, not pcb.** Since E20's spam test (2026-12-09 17:40: the external organizer's address on the spam list, then removed), Proton adds the test account's new Google invitations only rarely: one of two on 2026-12-10, after a move (Results above), none of the three on 2026-12-12. With the setting on and the address off the spam list, the reason is not known.
- So 16.1 to 16.3 and 16.4 ran with the Proton organizer (the controller's ruling), and the Google path through Thunderbird stays unchecked live.

The answers, all through `invitation_respond` on the Proton organizer's `pcb-e21 pro 2` (row `2da8df0d8662`, auto-added: an `AddressKeyPacket`, status `0`):

| # | Time (2026-12-12) | Call | Result | Row after | Emails at the organizer |
|---|---|---|---|---|---|
| 16.1.2 | — | `accepted`, switch off | `refused`, `pcb:answers-off` | — | none |
| 16.1.3 | — | `pcb account answers on` | exit 0; OPTIONS `calendar-auto-schedule`: `1` on the per-account URL, `0` on the compatibility URL | — | — |
| 16.1.4 | 17:25:19 | `accepted`, elicitation accepted | `reply` `sent` | upgraded (`SharedKeyPacket`, no `AddressKeyPacket`); status `3`; `notifications` `null`; one alarm served (the calendar's default) | one, `Accepted: pcb-e21 pro 2` |
| 16.1.7 | after 16.1.4 | `accepted` again | `reply` `none` | — | none |
| 16.1.7 | 17:28:05 | `tentative` | `reply` `sent` | not recorded | one, `Tentatively accepted: pcb-e21 pro 2` |
| 16.1.8 | after | `declined`, client without elicitation | `refused`, `pcb:unconfirmed-respond` | — | none |
| 16.1.8 | after | `declined`, elicitation declined | nothing sent | — | none |

16.1.6, the `Notifications` read-back: after pcb's `PUT …/personal` with `"Notifications": null`, Proton reads the row back with `null`, not with the calendar's alarms filled in. So the design's assumption holds, and pcb sees the alarms it wrote as held.

### 16.2 A weekly series

The Proton organizer's `pcb-e21 pro serie` (master `764bc51154bb`; one occurrence, 22 December, moved by the organizer: an exception row, status `0`).

- 17:29:52 `accepted`: `reply` `sent`; master status `3`; the exception row untouched at `0` (it was not answered before, so the reset changes nothing). One email, `Accepted: pcb-e21 pro serie`.
- An occurrence's `event_id`: `refused`, `pcb:invitation-occurrence`, nothing sent.
- An event the account organises: `refused`, `pcb:invitation`, `the event is not an invitation`. The refusal's hint said "make it in the Proton web app", which does not fit an agent's answer: it now says "nothing was sent" (commit `Hint "nothing was sent" when an agent's answer is refused`). A slip on the way: the agent's first pick was E21's own Google invitation of run 1, already accepted: `reply` `none`, nothing sent.

### 16.3 The switch off and on

`pcb account answers off`, then on again: OPTIONS on the per-account URL printed `1`, `0`, `1`.

**Organizer side of 16.1 to 16.3**, read by the author on 2026-12-13 16:30: since 2026-12-12 17:25 the Proton organizer's inbox held exactly three emails, one per answer sent, and none for the repeat, the refusals or the declined confirmation. Proton sent no email of its own beside pcb's.

### 16.4 Thunderbird on the per-account URL

The author added the per-account URL to Thunderbird (the client was last used at 16:24:18 on 2026-12-13). Invitations from the Proton organizer, `pro tb 1` and `pro tb 2` (16.4.1 to 16.4.3), 2026-12-13:

| # | Time | Thunderbird | pcb | Row | Emails |
|---|---|---|---|---|---|
| 16.4.1 | 17:18:40 | accept from the invitation bar (`pro tb 1`) | reply sent | not recorded | one |
| 16.4.2 | 17:19:21 | change to tentative | reply sent | upgraded; status `1`; `notifications` `[]`, no alarm served | one |
| 16.4.3 | 17:19:47 | accept `pro tb 2` with "Do not send a response" | reply sent, "accepted" (F1) | not recorded | one |
| — | 17:23:57 | decline a cancelled invitation (row `28f4e6c12df5`, `STATUS:CANCELLED`, SEQUENCE 1) | reply sent, "declined" (F2) | not recorded | one |
| — | 17:18:09, 17:18:14 | delete that invitation, and E21's Google invitation of run 1 | 403 `pcb:invitation` (by design) | unchanged | none |
| 16.4.4 | 17:22 to 17:25 | create a meeting the account organises, with an attendee | three times 403 `pcb:attendee-change` (F3) | none created | none |

The organizer's inbox held four emails for these, one per answer sent. The cancelled event was one the author made by mistake; its "declined" email is the F2 reply. 16.4.5 (`SCHEDULE-AGENT` on exception rows of an organised meeting) was not run: it needs 16.4.4's meeting.

Alarms: Thunderbird sent no VALARM with its tentative (16.4.2), so the row read `[]` and served none. With an answer from a calendar app, pcb writes the client's alarms as sent (design §6.3), so this is as designed. The MCP path gives the calendar's defaults (`null`, 16.1.4) instead.

### 16.5 Decline, both paths

- 17:37:56: the author declined `pcb-e21 pro 2` in Thunderbird, with a response. 403 `pcb:invitation`, `only the alarms of an invitation can change` (F4); Thunderbird showed "maybe" again. Nothing was sent.
- 20:29: the proxy's capture showed why: Thunderbird's decline adds `CREATED:<now>`, a line pcb never serves and did not count as Thunderbird noise. Fixed (commit `Ignore Thunderbird's CREATED line on an invitation`).
- 20:40:33, with the fix: the same decline in Thunderbird. PUT 204, reply sent, "declined"; row status `2`; Thunderbird showed declined; one email, `Declined: pcb-e21 pro 2`. The row kept its one alarm: Thunderbird sent back the VALARM pcb served (the client's alarms are written as sent).
- 20:41:59: the agent declined `pcb-e21 pro serie` through `invitation_respond`. `reply` `sent`; master status `2`; `notifications` `[]` (the default alarm removed: the MCP rule, design §6.5); the 22 December exception stayed `0`. One email, `Declined: pcb-e21 pro serie` (the author, at 16.6).

16.5 as written (an MCP accept on a new Proton invitation, one email or two) was not run again: 16.1.4 had answered it with the Proton organizer, one email per answer.

### Google organizer (2026-12-13, the agent alone)

Asked by the author after the run above: the external organizer end to end, with pcb and the Google connectors only. All times UTC.

- 21:25:07: the external organizer invites the test account to `pcb-e21 g1` (Google Calendar connector, notifications on). 21:25:11: the email is in the test account's inbox, unread, not in spam (`pcb-lab probe mail-folders`). Proton had not added it to the calendar 15 minutes later (`probe invitation-rows`, every minute).
- 21:40:16: the organizer moves the event one hour later. 21:40:38: Proton adds the row (`43921fe49290`, no `AddressKeyPacket`: an external organizer's shape, as E20). So an organizer's update can make Proton add an invitation it had not added; on 2026-12-12 a move did not (16.1), so this is not a rule.
- One `pcb` login (16.g, a CAPTCHA the author solved; 16.g-resume at 21:45:00, ready), the author's `--extra-login`. `pcb serve`, the answers switch on.
- 21:46:16: `invitation_respond` accepted (confirmation asked and accepted): reply `sent`. Google's guest list: accepted at 21:46:23.
- 21:47:09: a CalDAV PUT on the per-account URL changing the account's `PARTSTAT` to `TENTATIVE`, with a `CREATED` and an `X-MOZ-GENERATION` line as Thunderbird adds: 204, reply sent at 21:47:17. Google: tentative at 21:47:23.
- 21:47:42: `invitation_respond` declined: reply `sent`; Google: declined at 21:47:51. The same answer again: reply `none`, nothing sent.
- The row afterwards: the account's status 2, `Notifications` `[]` (the agent's decline removes the alarms, design §6.5). The REPLY messages are not listed by a Gmail search (Google applies them), as in run 1.
- 21:48: the organizer deletes the event with notifications. The cancellation email reached the test account's inbox at 21:48:31; Proton had not applied it to the row 9 minutes later (still `STATUS:CONFIRMED`), so the refusal of an answer to a cancelled invitation (F2's fix) could not be checked live with Google; it is checked against the fake Proton.
- Clean-up: the switch off, `pcb serve` stopped, the CalDAV client removed, `pcb logout` (revoked). The test account's row is left for the author to delete in its Proton Calendar (pcb refuses deleting an invitation).

### Findings and fixes

| # | Finding | Outcome |
|---|---|---|
| F1 | Thunderbird's "Do not send a response" (16.4.3): pcb sent the reply anyway | A Thunderbird limit. Its source (comm-central, `calendar/itip/CalItipMessageSender.sys.mjs`) shows that the response mode NONE only skips Thunderbird's own iMIP message. It adds no `SCHEDULE-AGENT` and no `Schedule-Reply` header, so the PUT is the one an answer with a response sends, and pcb cannot tell. pcb sends the reply in every case from Thunderbird; `docs/thunderbird.md` says so. Design §6.3's open question is answered: no |
| F2 | A cancelled invitation (`STATUS:CANCELLED`) declined in Thunderbird: pcb sent a REPLY | Fixed, commit `Refuse an answer to a cancelled invitation`: refused 403 `pcb:invitation`, `the organizer cancelled this event: it cannot be answered`, from a calendar app and from the MCP tool; its alarms still change |
| F3 | The plan's 16.4.4 asked Thunderbird to create a meeting the account organises: pcb refuses attendees by design (`pcb:attendee-change`, phase 3) | A plan defect. Dropped from this run (the controller's ruling): the served `SCHEDULE-AGENT=CLIENT` stays covered by unit tests, and its live check moves to phase 3 |
| F4 | Thunderbird's decline adds a `CREATED` line: refused 403 `pcb:invitation` | Fixed, commit `Ignore Thunderbird's CREATED line on an invitation`: `CREATED` joins `DTSTAMP`, `LAST-MODIFIED` and `X-MOZ-*` as a client's noise on an invitation. Checked live after the fix (16.5) |

Also fixed: the MCP refusal's hint (16.2, commit `Hint "nothing was sent" when an agent's answer is refused`). Added for the run: `pcb-lab probe mail-folders` and the `notifications` field of `probe invitation-rows` (commit `Add pcb-lab probes for the mail folders and the alarms read back`).

Against design §6.2 to §6.5: the switch, OPTIONS on the per-account URL only, the order upgrade, email, status, one email per answer, the refusals, a series answer, the alarms rule of each path: **pass** [verified: live 2026-12-12 and 2026-12-13]. "Do not send a response" recorded without an email: **fails**, a Thunderbird limit (F1). Thunderbird keeping its own emails for organised meetings: **not run** (phase 3).

## Live run shape (Task 2 step 6, controller)

On the test account only, no new login (the existing `pcb-lab` session is resumed), through `scripts/live/run.sh` (`live --lab …`). The shape:

```
pcb-lab probe invitation-rsvp --state-dir @LAB@ --calendar <cal> --event <row> --answer accepted --transport drafts --yes --json
pcb-lab probe invitation-rsvp --state-dir @LAB@ --calendar <cal> --event <row> --answer tentative --transport direct --yes --json
```

1. The external organizer (Gmail) sends two invitations to the test account. The probe answers the first with `--transport drafts`, the second with `--transport direct`. Read in the organizer's mailbox whether each REPLY arrived and renders as an answer, and in the organizer's calendar whether the test account's status shows.
2. A Proton organizer's invitation (the author sends it): the probe answers its auto-added row, so that the upgrade is exercised.

Record for each: the answer, `upgrade`, `reply` (scheme, status, code), `draft_state_after`, `attendee_put`, `row_after`, whether the REPLY arrived and is read as an answer, and whether `send/direct` serves a third-party client. No address and no ID.
