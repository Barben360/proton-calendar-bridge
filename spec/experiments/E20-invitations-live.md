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

**Step 1 answered at login; the rest not measured yet.** The `Other` lab session of 2026-11-12 was granted the `mail` scope on the free test account. Everything else waits for the live run (HUMAN-CHECKS step 15). Two outcomes stop the plan until the author decides (design §5, "Gate after phase 0"): no mail scope for `Other`, and Proton not adding or updating invitations from external organizers.

## Existing evidence (step 1)

The scope lists the lab logins of 2026-11-12 (HUMAN-CHECKS step 2) were granted, each with its `x-pm-appversion`:

| Session | Identity | `mail` | `calendar` | Scopes granted |
|---|---|---|---|---|
| 2a | `Other` | yes | yes | full, self, payments, keys, parent, user, loggedin, nondelinquent, mail, vpn, calendar, drive, docs, pass, verified, settings, wallet, lumo, meet |
| 2c | `web-calendar@5.0.131.2` | yes | yes | full, self, payments, keys, parent, user, loggedin, nondelinquent, mail, calendar, verified, settings, meet |
| 2d | `external-drive-caloxide@0.2.1-stable` | no | no | full, self, user, loggedin, nondelinquent, drive, docs, verified, settings |

`Other` is granted `mail` at login on the free test account [verified at login 2026-11-12, HUMAN-CHECKS step 2]. Paid plans are assumed to have it too (design §5, gate). A scope granted at login does not prove the endpoints answer: `pcb-lab probe mail-access` checks that.

## Method

The author plays both counterparties by hand in their own apps (a second free Proton account made only for this, "the Proton organizer", and an external Gmail mailbox, "the external organizer"). pcb and `pcb-lab` never log into either. Their addresses are in the local `~/.config/pcb-live/invitations.env` (`PCB_E20_PROTON_ORGANIZER`, `PCB_E20_EXTERNAL_ORGANIZER`; template `scripts/invitations.env.example`), never in the repository: this page and the report call them by role.

**The author never opens the test account's inbox during the sitting.** Opening an invitation email makes the web app update the row itself, which would spoil what is measured. The author works in Settings, and opens the Calendar view only for the answer actions (15.1.5, 15.2.5, 15.5, 15.6).

Each author action is timed in UTC. After each, the agent records two views of the test account:

- the server's rows, with `pcb-lab probe invitation-rows`: per row modified since the action, a hashed UID (12 hex), which key packets are present, `AddressID`, `SharedEventID`, `IsOrganizer`, the attendee statuses, `RecurrenceID` and the part counts by card type. No content, no address;
- pcb's rendered view of the same rows: the served ICS through CalDAV after the next `pcb serve` pass (it syncs every 30 s; `pcb sync` is a no-op while it runs). Recorded: whether ORGANIZER is present and whose (a role only), the account's own ATTENDEE `PARTSTAT`, `STATUS`, `SEQUENCE`.

Probes, all resuming one saved `pcb-lab` session (the sitting's single `pcb-lab` login; probes are not logins):

| Probe | What it reads or writes |
|---|---|
| `pcb-lab probe mail-access` | scopes of the session; `GET /mail/v4/messages?Limit=1` (field names only, `AttachmentInfo`, `Sender.IsProton`); `GET /core/v4/events/latest` and one core event (whether a `Messages` key exists); `GET /settings/calendar` (`AutoImportInvite`) |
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

Step 1: existing evidence above. Everything else: **no live measurement yet** (HUMAN-CHECKS step 15). Fill, per step above: what was seen, the rows' facts (hashed UID only), the served ICS facts, pass or fail against the design's assumptions, and the UTC time of each action.

## Feeds

The E20 report goes to the author before phases 1a and 2a start (design §5, gate). It sets phase 1's list of fixes (one issue per finding served wrong), the mail transport and ParentID question of phase 2 together with phase 2a's own check, and whether pcb ingests external attendees' REPLYs (design §6.6, issue https://github.com/Barben360/proton-calendar-bridge/issues/123). Design §6.1's `AutoImportInvite` read uses the `GET /settings/calendar` answer recorded here.
