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
- A Proton organizer's invitation, measured 2026-12-11 (run 3): the upgrade with pcb's rewrapped session key answered 200/1000, the REPLY went out by draft in the internal scheme (end-to-end encrypted) and the draft read `sent`, the attendee status PUT answered 200/1000. The row read back with a `SharedKeyPacket` instead of its `AddressKeyPacket` and `AddressID`, and the account's status 3. The organizer's calendar showed the account as accepted, and exactly one email arrived (read by the author). How Proton renders that email is left to the end-to-end check.
- Not measured: a PGP/MIME recipient (an external organizer with a published key).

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

## Live run shape (Task 2 step 6, controller)

On the test account only, no new login (the existing `pcb-lab` session is resumed), through `scripts/live/run.sh` (`live --lab …`). The shape:

```
pcb-lab probe invitation-rsvp --state-dir @LAB@ --calendar <cal> --event <row> --answer accepted --transport drafts --yes --json
pcb-lab probe invitation-rsvp --state-dir @LAB@ --calendar <cal> --event <row> --answer tentative --transport direct --yes --json
```

1. The external organizer (Gmail) sends two invitations to the test account. The probe answers the first with `--transport drafts`, the second with `--transport direct`. Read in the organizer's mailbox whether each REPLY arrived and renders as an answer, and in the organizer's calendar whether the test account's status shows.
2. A Proton organizer's invitation (the author sends it): the probe answers its auto-added row, so that the upgrade is exercised.

Record for each: the answer, `upgrade`, `reply` (scheme, status, code), `draft_state_after`, `attendee_put`, `row_after`, whether the REPLY arrived and is read as an answer, and whether `send/direct` serves a third-party client. No address and no ID.
