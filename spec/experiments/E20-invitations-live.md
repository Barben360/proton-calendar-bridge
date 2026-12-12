# E20 — What Proton does with invitations by itself

Phase 0 of the invitations design (`spec/designs/2026-12-09-invitations-design.md`, §5; epic https://github.com/Barben360/proton-calendar-bridge/issues/115, issue https://github.com/Barben360/proton-calendar-bridge/issues/116). Gate before phases 1a and 2a.

## Question

When an invitation reaches the test account's inbox, what does Proton's server do to the calendar without anybody opening the email, and what does pcb see of it?

- Does `x-pm-appversion: Other` have the mail scope?
- For an external organizer and a Proton organizer: is a row created or changed on a new REQUEST, an update, a moved occurrence, a CANCEL? Which key packets and parts does it carry? Is a cancelled row deleted or `STATUS:CANCELLED`? Is the account's `PARTSTAT` reset by a higher SEQUENCE?
- What changes with Proton's `AutoImportInvite` off, for a message in Spam?
- When the test account organises, does an attendee's answer reach the organizer's row without opening the email?
- What does the Proton web app do when the account answers a Proton organizer (a REPLY email or none)?
- Can alarms on an invitation row be written without touching the organizer's parts, and do they survive an organizer update?

## Current conclusion

**Measured live on 2026-12-09 (HUMAN-CHECKS step 15, Results below). The gate of design §5 passes; two findings need the author before phase 1 reaches main or phase 2 starts.**

- **Mail.** `GET /mail/v4/messages` answers 200/1000 to the `Other` session, though that session's scope list, as read at login, is `self, parent, user, twofactor`: the list predates the two-factor step. The gate passes on the endpoint (the controller's ruling). The scopes after two-factor are still to be read before phase 2 (finding F2).
- **Proton adds invitations on its servers**, inbox never opened, within 60 s, from an external and from a Proton organizer. It applies their updates, a moved occurrence (as a separate exception row, the master untouched) and a cancellation (the row is kept, `STATUS:CANCELLED`, SEQUENCE up). Nothing changed later at 5 minutes. With the setting off, or the sender on the spam list, nothing is added, not even on an update, and turning the setting back on imports nothing after the fact.
- **Two row shapes.** An external organizer's row carries a `SharedKeyPacket` and a `SharedEventID`, clear and encrypted parts, and lists the organizer as an attendee; it never carries an `AddressKeyPacket`, so the attendee-based rule (foreign ORGANIZER with an ATTENDEE, design §6.1) is what makes it an invitation. A Proton organizer's row carries an `AddressKeyPacket`, an `AddressID` and a `SharedEventID`, signed parts only, and the account as the one attendee; when the account answers, Proton replaces the `AddressKeyPacket` with a `SharedKeyPacket` (the upgrade).
- **The account's answer is reset** to needs-action by Proton when the organizer updates the event after it, with both organizers.
- **Attendees' answers to a meeting the account organises** reach its row on the server, from both counterparties, inbox never opened: design §6.6 is not needed. **The web app's answer to a Proton organizer sends a REPLY email** as well.
- **Alarms** written with `PUT …/personal` leave the organizer's parts untouched and are served, but **are lost when the organizer updates the event** (finding F1).
- pcb rendered every row, both shapes, as invitations: the organizer's role, the account's `PARTSTAT`, `STATUS`, `SEQUENCE`, `RRULE` and exceptions as Proton holds them; no row refused.

Findings, each an issue:

| # | Finding | Needs |
|---|---|---|
| F1 (https://github.com/Barben360/proton-calendar-bridge/issues/132) | An alarm set on an invitation is lost when the organizer updates it (15.7) | the author's decision before `feat/invitations` reaches main |
| F2 (https://github.com/Barben360/proton-calendar-bridge/issues/133) | The scope list read at login has no `mail` while the mail endpoint answers (15.0) | reading the scopes after two-factor, before phase 2 |
| F3 (https://github.com/Barben360/proton-calendar-bridge/issues/134) | The upgrade changes a row's key packets, which pcb's key-packet pin refuses: an alarm edit on a Proton invitation pcb stored before the account answered it in the web app should answer 403 `pcb:untrusted-key` [inferred from `internal/service/write.go`, not exercised live] (15.2.5, 15.6) | a test against the fake, then a fix |

## Existing evidence (step 1)

The scope lists the lab logins of 2026-11-12 (HUMAN-CHECKS step 2) were granted, each with its `x-pm-appversion`:

| Session | Identity | `mail` | `calendar` | Scopes granted |
|---|---|---|---|---|
| 2a | `Other` | yes | yes | full, self, payments, keys, parent, user, loggedin, nondelinquent, mail, vpn, calendar, drive, docs, pass, verified, settings, wallet, lumo, meet |
| 2c | `web-calendar@5.0.131.2` | yes | yes | full, self, payments, keys, parent, user, loggedin, nondelinquent, mail, calendar, verified, settings, meet |
| 2d | `external-drive-caloxide@0.2.1-stable` | no | no | full, self, user, loggedin, nondelinquent, drive, docs, verified, settings |

`Other` is granted `mail` at login on the free test account [verified at login 2026-11-12, HUMAN-CHECKS step 2]. Paid plans are assumed to have it too (design §5, gate). A scope granted at login does not prove the endpoints answer: `pcb-lab probe mail-access` checks that. E20's own session showed a shorter list at login, without `mail`, while the endpoint answered (15.0 below).

## Method

The author plays both counterparties by hand in their own apps (a second free Proton account made only for this, "the Proton organizer", and an external Gmail mailbox, "the external organizer"). pcb and `pcb-lab` never log into either. Their addresses are in the local `~/.config/pcb-live/invitations.env` (`PCB_E20_PROTON_ORGANIZER`, `PCB_E20_EXTERNAL_ORGANIZER`; template `scripts/invitations.env.example`), never in the repository: this page and the report call them by role.

**The author never opens the test account's inbox during the sitting.** Opening an invitation email makes the web app update the row itself, which would spoil what is measured. The author works in Settings, and opens the Calendar view only for the answer actions (15.1.5, 15.2.5, 15.5, 15.6).

Each author action is timed in UTC. After each, the agent records two views of the test account:

- the server's rows, with `pcb-lab probe invitation-rows`: per row modified since the action, a hashed UID (12 hex), which key packets are present, `AddressID`, `SharedEventID`, `IsOrganizer`, the attendee statuses, `RecurrenceID` and the part counts by card type. No content, no address;
- pcb's rendered view of the same rows: the served ICS through CalDAV after the next `pcb serve` pass (it syncs every 30 s; `pcb sync` is a no-op while it runs). Recorded: whether ORGANIZER is present and whose (a role only), the account's own ATTENDEE `PARTSTAT`, `STATUS`, `SEQUENCE`.

Probes, all resuming one saved `pcb-lab` session (the sitting's single `pcb-lab` login; probes are not logins):

| Probe | What it reads or writes |
|---|---|
| `pcb-lab probe mail-access` | scopes of the session: the saved list (`scopes`, the login answer's, before two-factor) and `GET /core/v4/auth/scopes` (`session_scopes`, `has_mail_scope_session`, `auth_scopes`: as Proton holds them now, issue https://github.com/Barben360/proton-calendar-bridge/issues/133); `GET /mail/v4/messages?Limit=1` (field names only, `AttachmentInfo`, `Sender.IsProton`); `GET /core/v4/events/latest` and one core event (whether a `Messages` key exists); `GET /settings/calendar` (`AutoImportInvite`) |
| `pcb-lab probe invitation-rows` | the facts above, per row modified since `--since` |
| `pcb-lab probe invitation-alarm` | `PUT …/personal` with one alarm on one event; the only write, needs `--yes` |

Recordings (`--record-dir`) are redacted by `internal/lab/redact`, stay local (`spec/experiments/raw/` is git-ignored) and are never quoted with an address or an ID. Tested offline against the shared fake: `internal/lab/probe/invitations_test.go`, `cmd/pcb-lab`.

### The steps (design §5), and what measures each

| # | Question | Measured by |
|---|---|---|
| 1 | Mail scope with `Other`; mail endpoints; `AttachmentInfo`, `Sender.IsProton`; message events in the core feed | existing evidence above; `probe mail-access` at the start of the sitting (15.0) |
| 2 | Setting on (default), external organizer: new REQUEST, update with a higher SEQUENCE, update to one occurrence, CANCEL. Row created or changed unopened? Keys and parts? Cancelled row deleted or `STATUS:CANCELLED`? `PARTSTAT` reset on a higher SEQUENCE? | 15.1: the author's actions in the external organizer's calendar; `probe invitation-rows` and pcb's view after each |
| 3 | The same with a Proton organizer (linked rows: `SharedEventID`) | 15.2: the same actions in the Proton organizer's web app |
| 4 | Setting off: a new REQUEST and an update | 15.3: the author turns "Add to calendar and mark as pending" off in Settings; the external organizer sends and updates |
| 5 | An invitation delivered to Spam; a PGP-encrypted one | Spam: 15.4, the external organizer's address on the spam list (Settings, Filters). **PGP: not measurable with these counterparties**: Gmail cannot send PGP, and a Proton organizer reaching a Proton account is Internal, not PGP. Left open; a counterparty with a PGP key (a Thunderbird mailbox with a key) would measure it |
| 6 | The test account organises (web app) and attendees reply: does the organizer's row get the attendee's status unopened? | 15.5: both counterparties accept in their own apps; `probe invitation-rows` on the organizer's row, `attendee_statuses` |
| 7 | RSVP by `pcb-lab`: `upgrade`, attendees PUT, draft-and-send and `send/direct` REPLY | **Not in E20: moved to phase 2a's live check** (https://github.com/Barben360/proton-calendar-bridge/issues/119). It sends email and writes the account, which is the code phase 2a builds; E20 only reads |
| 8 | The same answer in the Proton web app to a Proton organizer: does it also send a REPLY email (`X-PM-PROTON-REPLY:true`)? | 15.6: the account answers in its web app; the author watches the Proton organizer's inbox for a reply email; `probe invitation-rows` for the status. The research contradicts itself on this (design §5), so WebClients is read again for it (read, never copied) |
| 9 | `Overwrite:1` on the sync call: what it does to an auto-added row | **A source reading only** (WebClients, never copied). Not measured: it would write an invitation row with a flag whose effect is unknown. A measurement is one more phase 2 or 3 live item if the reading is unclear |
| 10 | Alarms on an invitation row through `PUT …/personal`: written without touching the organizer's parts, kept across an organizer update | 15.7: `probe invitation-alarm` on a 15.1 row, then the external organizer changes that event again; `probe invitation-rows` (parts unchanged), pcb's view |

## Results

Run on 2026-12-09, all times UTC. Rows by hashed UID (12 hex, as `probe invitation-rows` prints it), counterparties by role. Attendee statuses are Proton's codes in the probe's order: `0` needs-action, `3` accepted (pcb served `NEEDS-ACTION` and `ACCEPTED` for them). Every row was read at +60 s after the action, and again at 5 minutes where stated; "server-side" means the test account's inbox was never opened. Times of the author's actions are as the author reported them, to a few seconds. No `serve.log` line of the `refused` or `not confirmed` kind in the whole run.

### The run

- Logins: four, each with the author's `--extra-login`: 15.0a (`pcb`) and 15.0b (`pcb-lab`), and each met a CAPTCHA, which the author solved; each resume was the further login.
- `pcb serve` listened on port 1081 (1080 was held by the author's own `pcb-ui`). It stopped at 15:31 with the agent's process and was restarted at 17:47: 15.3 and 15.4 used the probe only. After quiet passes it slowed to its 5-minute idle interval (15.2.6's view waited for it).
- At the author's request, the agent played the external organizer through a Google Calendar connector the author had signed in (15.1, 15.3, 15.4, 15.5, 15.7); the author did every action in Proton (the test account's Settings and Calendar view, and the Proton organizer).
- `pass-cli` keeps its key in the kernel session keyring, which a tmux server that outlived its login session had revoked: `pass-cli` failed from inside that tmux, so the agent ran outside it (HUMAN-CHECKS, run root).
- Clean-up: the external organizer's events deleted at 18:41:29, the test account's `pcb-e20` events at 18:48:06.

### 15.0 Mail access and the setting (step 1)

`probe mail-access`, before 15.1:

| Read | Result |
|---|---|
| Scope list of the session (as recorded at login) | `self, parent, user, twofactor`: no `mail`, no `calendar` |
| `GET /mail/v4/messages?Limit=1` | 200, code 1000 |
| `AttachmentInfo`, `Sender.IsProton` | both present (34 field names, among them `ExternalID`, `Flags`, `LabelIDs`, `NumAttachments`) |
| `GET /core/v4/events/latest`, then one core event | 200/1000; the event has no `Messages` key |
| `GET /settings/calendar`, `AutoImportInvite` | 200/1000; `1` (on) |

The scope list is the one the login answered before the two-factor step, so it does not show what the session holds after it; the mail endpoint answering is what the gate rests on (the controller's ruling: **pass**). Reading `/core/v4/auth/scopes` after two-factor is still to do before phase 2 (F2). A core event without `Messages` says only that no message changed in it. `AutoImportInvite` read `1`, then `0` and `1` as the author toggled it (15.3).

### 15.1 External organizer, setting on (step 2)

| Action (UTC) | Row at +60 s | pcb's view |
|---|---|---|
| 15.1.1 new event `pcb-e20 ext 1`, 13:47:54 (a first try at 13:42:59 invited the wrong account; not counted) | `cdf8ba18804e` **created** server-side; `is_organizer` 0; `SharedKeyPacket` + `SharedEventID`, no `AddressKeyPacket`, `AddressID` or `CalendarKeyPacket`; statuses [3, 0] (two attendees: the organizer, accepted, and the account); parts calendar_clear 1, shared_clear 1, shared_encrypted 1, personal 0. No late change at the 5-minute reading (13:53:00) | organizer someone else; 2 attendees; own `NEEDS-ACTION`; `STATUS:CONFIRMED`; `SEQUENCE:0` |
| 15.1.2 moved, 13:50:04 | `cdf8ba18804e` changed; same packets, statuses and part counts | new DTSTART; `SEQUENCE:1`; `NEEDS-ACTION` |
| 15.1.3 weekly series `pcb-e20 ext series`, COUNT=4, 13:51:35 | `60bef0a72f65` created; same shape; statuses [0, 3]; `recurrence_id` null | 2 attendees; `NEEDS-ACTION`; `CONFIRMED`; `SEQUENCE:0`; `RRULE:FREQ=WEEKLY;COUNT=4` |
| 15.1.4 one occurrence moved (this occurrence only), 13:53:11 | only a new **exception row** of `60bef0a72f65`, `recurrence_id` 2026-12-18T09:00Z; the master untouched; same shape; statuses [3, 0] | one exception, its `RECURRENCE-ID` the original start; exception `SEQUENCE:1`, master `SEQUENCE:0` |
| 15.1.5a the account accepts `pcb-e20 ext 1` in its Calendar view, 14:09:06 | statuses [3, 3]; **not upgraded** (it never had an `AddressKeyPacket`); parts unchanged. The external organizer's calendar shows the account accepted (the REPLY reached it) | — |
| 15.1.5b moved again, 14:09:28 | statuses [3, 0]: **the account's answer reset** to needs-action; same packets | `SEQUENCE:2`; own `NEEDS-ACTION` |
| 15.1.6 cancelled (delete, notify all), 14:10:59 | `cdf8ba18804e` **kept**, changed; same packets | served (200); `STATUS:CANCELLED`; `SEQUENCE:3`; no VALARM (none before: no alarm on the row) |

Against the design: auto-add, updates, a moved occurrence and a cancellation are all applied server-side (**pass**); a cancelled row is kept as `STATUS:CANCELLED` (**pass**); a higher SEQUENCE resets the account's answer. Design §3's "auto-added rows carry an `AddressKeyPacket`" **fails** for an external organizer.

### 15.2 Proton organizer, setting on (step 3)

| Action (UTC) | Row at +60 s | pcb's view |
|---|---|---|
| 15.2.1 new event `pcb-e20 pro 1`, 14:21:58 | `1b56a8665fc7` created server-side. **Another shape**: `AddressKeyPacket` + `AddressID` + `SharedEventID`, no `SharedKeyPacket` or `CalendarKeyPacket`; parts shared_signed 1, shared_encrypted_signed 1 (no clear part, no calendar part); statuses [0] (one attendee, the account: the organizer is not listed as one) | organizer someone else; 1 attendee; own `NEEDS-ACTION`; no `STATUS`; `SEQUENCE:0` |
| 15.2.2 moved, 14:23:52 | changed; same shape; [0] | new DTSTART; `SEQUENCE:1`; `NEEDS-ACTION` |
| 15.2.3 weekly series `pcb-e20 pro series` ×4, 14:29:42 | `2740bca19e7c` created; same shape; [0] | `RRULE:FREQ=WEEKLY;COUNT=4`; `NEEDS-ACTION`; `SEQUENCE:0` |
| 15.2.4 one occurrence moved, 14:36:40 | only an exception row of `2740bca19e7c`, `recurrence_id` 2026-12-17T16:00Z; master untouched; same shape; [0] | one exception; exception `SEQUENCE:1`, master `SEQUENCE:0` |
| 15.2.5a the account accepts `pcb-e20 pro 1` in its Calendar view, 14:45:02 | **upgraded**: `AddressKeyPacket` and `AddressID` gone, `SharedKeyPacket` present (with `SharedEventID`); parts still signed only; [3]. The Proton organizer's Calendar view shows the account accepted (its inbox not looked at) | own `ACCEPTED`; `SEQUENCE:1` |
| 15.2.5b the organizer moves it again, 14:47:26 | stays upgraded; [0]: **answer reset** | `SEQUENCE:2`; own `NEEDS-ACTION` |
| 15.2.6 the organizer deletes it, 15:24:53 | `1b56a8665fc7` **kept**; parts now calendar_clear 1, shared_clear 1, shared_encrypted_signed 1 (shared_signed gone); `SharedKeyPacket`; [0] | (pass 15:28:29) organizer someone else; 1 attendee; `NEEDS-ACTION`; `STATUS:CANCELLED`; `SEQUENCE:3` |

Against the design: the same server-side behaviour as 15.1 (**pass**); rows linked by `SharedEventID` (**pass**); the account's answer shows in the organizer's Calendar view (**pass**; whether through the link alone is not told apart from the REPLY email 15.6 shows the web app sends). The upgrade happens on the answer as the research describes (**pass**), and it changes the row's key packets: pcb's pin assumes it never happens (F3).

### 15.3 Setting off (step 4)

Off at 17:18:18 (`AutoImportInvite` 0; no row at baseline). The external organizer sent `pcb-e20 ext off 1` at 17:18:43 (no row at 17:19:52) and moved it at 17:20:19 (no row at 17:21:21 nor at 17:24:02). Back on at 17:26:46 (`AutoImportInvite` 1): the event was **not** imported after the fact (still no row). With the setting off Proton adds nothing, not even on an update (**pass**, design §3).

### 15.4 Spam (step 5)

The external organizer on the test account's spam list; it sent `pcb-e20 ext spam 1` at 17:30:33: no row at 17:31:35 nor at 17:35:41. **An invitation from a sender on the spam list is not added.** Removed from the list at 17:40:43. The PGP half is **not measurable with these counterparties** (Gmail sends no PGP; Proton to Proton is Internal): still open.

### 15.5 The account organises (step 6)

`pcb-e20 org 1`, created in the test account's Calendar view inviting both counterparties, 17:43:08: row `a46b20976911`, `is_organizer` 1, `SharedKeyPacket` + `SharedEventID`, parts calendar_signed 1, shared_signed 1, shared_encrypted_signed 1, statuses [0, 0]; pcb served the account as organizer, 2 attendees, `CONFIRMED`, `SEQUENCE:0` (pass 17:47:06).

| Answer (UTC) | Row |
|---|---|
| The external organizer accepts in Google Calendar (a REPLY by email to the test account), 17:47:15 | [3, 0] at 17:48:19 and at 17:52:20: **applied server-side** |
| The Proton organizer accepts from its Calendar view (the author, from memory), 18:21:59 | [3, 3] at 18:22:54: **applied server-side**; pcb served both `PARTSTAT=ACCEPTED` |

Proton applies both counterparties' answers itself: design §6.6 (pcb reading replies) is **not needed**.

### 15.6 The account answers a Proton organizer (step 8)

The Proton organizer invited the test account (`pcb-e20 pro answer 1`, row `c0411a93fa90`); the author accepted in the test account's Calendar view. **REPLY email: yes**: one reached the Proton organizer's inbox (the author, 18:29:40). The row is upgraded (`SharedKeyPacket` + `SharedEventID`, no `AddressKeyPacket`), statuses [3], parts shared_signed and shared_encrypted_signed; pcb served organizer someone else, own `ACCEPTED`, `SEQUENCE:0`. Design §3's "for a Proton organizer it sends no email" **fails**.

### Steps 7 and 9

Step 7 is phase 2a's live check (https://github.com/Barben360/proton-calendar-bridge/issues/119). Step 9 (`Overwrite:1`) has no live step; its source reading is not recorded here.

### 15.7 An alarm on an invitation (step 10)

- 18:32:13: `probe invitation-alarm --minutes 10` on the master of `60bef0a72f65` (the external series): `PUT …/personal` with `{"Notifications":[{"Type":1,"Trigger":"-PT10M"}],"Color":null}` answered **200, code 1000**. The row's `modify_time` moved to 18:32:16; its key packets and parts are those of 15.1.3 (calendar_clear 1, shared_clear 1, shared_encrypted 1, personal 0): **the organizer's parts untouched**. pcb served `TRIGGER:-PT10M` on the master (pass 18:34:02).
- 18:35:14: the external organizer moved the whole series. Proton changed the row at 18:35:40: same key packets and part counts, statuses [0, 3]. pcb (pass 18:36:36): new DTSTART, master `SEQUENCE:1`, no exception left (Google dropped the moved occurrence when the series moved), **no VALARM**; the same at 18:40:42.

The write works as designed (**pass**), but **the alarm is lost on the organizer's update** (**fail**, F1): the same pcb served it before the update, so Proton reset the row's notifications.

## Feeds

The E20 report goes to the author before phases 1a and 2a start (design §5, gate). It sets phase 1's list of fixes (one issue per finding served wrong), the mail transport and ParentID question of phase 2 together with phase 2a's own check, and whether pcb ingests external attendees' REPLYs (design §6.6, issue https://github.com/Barben360/proton-calendar-bridge/issues/123). Design §6.1's `AutoImportInvite` read uses the `GET /settings/calendar` answer recorded here.
