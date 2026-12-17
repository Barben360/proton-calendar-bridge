# 0027 — Invitations received on a SimpleLogin alias: add them, follow them, answer as the alias

- **Date**: 2026-12-16
- **Decided by**: author (automatic, behind a switch that is off by default; the limit on forged senders; the design approved), the rest the agent's calls, marked [call] in the design
- **Status**: accepted, built (https://github.com/Barben360/proton-calendar-bridge/issues/153), checked live on 2026-12-17 (`spec/experiments/E22-alias-invitations-live.md`). Amends decision 0025 ("Reading the mailbox" and "invitations forwarded from another address", both under *Not done*) and `spec/designs/2026-12-09-invitations-design.md` §4 (new invitations never reach the calendar through pcb)

Design: `spec/designs/2026-12-16-alias-invitations-design.md`, whose §9 holds what was measured before building. Proton matches a guest against the account's own addresses. So it neither adds an invitation sent to an alias, nor applies its changes, nor lets its web app answer it.

- **The aliases switch.** Per account, off by default: `pcb account aliases on|off`, ctl, `pcb-ui`. Turning it on needs Proton to allow mail, else exit 10. Off, pcb reads no received email. `pcb logout` turns it off and deletes its records.
- **Reading.** After a sync pass, at most once a minute, the message list since the last position. Opened: only an email that Proton marks as SimpleLogin's (`Sender.IsSimpleLogin`) and that has a calendar file. Its body is never decrypted.
- **Writing.** Through `events/sync`, into the default calendar. A sealed record per event (`aliases.sealed`), saved before each write, holds what the organizer last sent, the alias and the address to reply to. The record, not the stored row, decides what is newer, what the person deleted, and which dates to put back when Proton deletes them.
- **Who may change an event.** The organizer's own address or, until an email from there arrives, the sender whose email added the event, whose reverse alias is then forgotten. The copy sent to a second alias invited to the event changes nothing and is not shown. An email in which one of the headers pcb reads comes twice is not used.
- **Answering.** With the answers switch on too, by the paths and the exactly-once steps of decision 0025. The email goes from the mailbox's address to SimpleLogin's reverse alias (`Reply-To`, or `From` when the sender set none), and the status is recorded by writing the event again.
- **Own address invited too.** An answer from one of the account's addresses stays a direct one, whatever the record and the switch say, and that address is preferred to the alias. An answer as the alias never leaves directly.
- **Refusals**, of an answer as the alias. Aliases switch off: `pcb:aliases-off`. No usable reverse alias: `pcb:alias-no-reply`. A reply that holds one of the account's addresses: `pcb:reply-not-sent`, final, nothing sent.
- **Alert.** `alias-mail-unread`, a warning after an hour without being able to read the mail, or to read or write `aliases.sealed`; `pcb-ui` notifies it. Its fix is the cause's: a logout, which deletes the unfinished answers, the activity and the records, is named for a damaged file only.

Why:
- Automatic, rather than a file to import or an agent to ask: Proton never moves these events, so anything else leaves a meeting at its old time.
- SimpleLogin only: Proton's own mark says which emails to open, so no other email has to be. Other forwarders have no such mark.
- The message list, rather than the account's event feed: one call when nothing is new, and no report of every read or move in the mailbox.
- Two switches: one reads mail, the other sends it.
- The sender is checked because every guest holds the calendar file: `ORGANIZER` alone proves nothing.
- In doubt an answer is refused: an address shown to the organizer cannot be taken back, a refused answer can be given from the email.

Consequences and limits:
- pcb now reads received email, and changes the calendar without an action of the person's, for these events only.
- A forged change from a domain without DMARC cannot be told from a real one (author). `docs/security.md` says so.
- The first sender is not checked against the organizer: a guest who writes to the alias before the organizer does can change the event and receives the answers until an email from the organizer's address arrives. `docs/security.md` says so.
- A single date deleted while its series stays can come back, as Proton deletes such dates by itself too.
- The address check does not know other spellings of an address (`name+tag@`, the same name on another Proton domain), and refuses an address that contains one of the account's.
- After a logout, only events whose invitation came from the organizer's own address in the last 30 days are taken up again.
- Cost if wrong: `internal/proton/mail/forwarded.go`, `internal/store/aliases.go`, `internal/service/alias*.go` and the switch. Turning the switch off returns pcb to decision 0025.

Not done: other forwarding services and self-hosted SimpleLogin; organising a meeting as an alias; answering one occurrence.
