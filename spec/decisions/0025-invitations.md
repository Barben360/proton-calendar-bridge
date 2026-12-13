# 0025 — Invitations: serve them, and answer them from a calendar app or an agent

- **Date**: 2026-12-13
- **Decided by**: author (the feature's rules: no pcb command that acts on an event, agents get invitation tools, approach A of the design: pcb sends the reply through Proton's mail API; the counterparties of the live checks), the rest the agent's calls, marked [call] in the design
- **Status**: accepted; phases 1 and 2 built on `feat/invitations` (epic https://github.com/Barben360/proton-calendar-bridge/issues/115, issues 116 to 124; 123 closed, not needed), live checks E20 (2026-12-09) and E21 (2026-12-10 to 2026-12-13); amends SPEC §3 (invitations and their answers leave "Not planned"; organising meetings stays out), §9, §12, `spec/mapping.md` §7 and §8

Design: `spec/designs/2026-12-09-invitations-design.md` §2 to §6.5. Proton adds invitations, their updates and their cancellations to the calendar on its servers, without the email being opened (E20). So the gap pcb closes is answering from an app that is not Proton's. Phase 1 serves invitations as invitations; phase 2 answers them.

- **What pcb serves (phase 1).** An invitation is any event whose ORGANIZER is not one of the account's addresses and that has attendees, whatever its key packets (E20: an external organizer's rows never carry an `AddressKeyPacket`). It is served with the account's `PARTSTAT` from Proton's attendee statuses, `STATUS:CANCELLED` as stored, and the principal's `calendar-user-address-set`. On an invitation only the alarms change (`PUT …/personal`, never the organizer's parts) and, with the switch on, the account's answer; a client's own lines (`DTSTAMP`, `LAST-MODIFIED`, `CREATED`, `X-MOZ-*`) are ignored; any other change and a DELETE are 403 `pcb:invitation`. Proton's own "add invitations" setting (`AutoImportInvite`) is shown read-only in the CLI and `pcb-ui`.
- **The answers switch (phase 2).** Per account, off by default (it sends email in the person's name); `pcb account answers on|off`, ctl, `pcb-ui`. Turning it on needs Proton to allow mail (`GET /mail/v4/settings`), else exit 10. While on, `OPTIONS` on the account's own URLs (`/dav/<local-id>/`, not the compatibility URLs, which choose the account by password) advertises `calendar-auto-schedule`, and every ATTENDEE of a meeting the account organises is served with `SCHEDULE-AGENT=CLIENT` (render time, never stored), so the calendar app keeps sending those emails itself.
- **Answering from a calendar app.** On the account's own URLs, a PUT that changes only the account's `PARTSTAT` (accepted, tentative, declined) and the alarms is an answer; on the compatibility URLs the `PARTSTAT` stays ignored. The client's alarms are written as sent.
- **Answering through MCP.** `invitations_list` (`read`) and `invitation_respond` (`respond`, in the `full` profile). It asks the person by form elicitation, like `event_delete`; a client that cannot ask is refused unless the grant holds `unconfirmed-respond`. The optional `comment` goes in the REPLY's `COMMENT` only. Alarms follow Proton's rule: the calendar's defaults on accept or tentative, none on decline.
- **The effect, one answer of the account at a time, exactly once.** The upgrade of an auto-added row (its key re-wrapped to the calendar key), the REPLY email, the attendee status, status 0 on the exception rows of a series, the alarms, then the read-back. The email goes first for every organizer, a Proton one too (E20 15.6: Proton's web app emails one). Each step is recorded in a sealed per-account file (`answers.sealed`) before it is taken. A restart resumes from the step reached; an email marked sent is never sent again; a reply is never re-sent automatically. Retries of the status: 30 s, 2 min, 10 min, then hourly. Alerts `answer-outcome-unknown`, `answer-not-recorded`, `mail-scope-missing`; an activity list in the CLI and `pcb-ui`.
- **The transport.** A draft, then its send (`POST /mail/v4/messages`, the `invite.ics` attachment as `text/calendar; method=REPLY`), from the invited address to the organizer: internal scheme to a Proton address, PGP/MIME to a published key, clear otherwise. A timed-out send is resolved by reading the draft back (sent, or still a draft 15 minutes later: deleted, not sent). No `ParentID`, no address book.
- **Refusals.** Switch off: `pcb:answers-off`. One occurrence: `pcb:invitation-occurrence`. The account's own event, a cancelled invitation, an address whose key is not unlocked, two addresses with different answers: `pcb:invitation`. The email failed: 502 `pcb:reply-not-sent`, nothing recorded. Outcome unknown: 504 `pcb:reply-outcome-unknown`. More than 20 replies an hour: 429 `pcb:too-many-answers`. A different answer still in flight: 503 `pcb:answer-in-flight`. The event changed since the plan: 412, nothing sent.

Why:
- One path for Thunderbird, a later Apple Calendar and agents, with no Proton Mail Bridge and no mail account in the calendar app (design §4, approach A).
- Email first, status second, as Proton's web app does: a status recorded while the reply did not leave is the failure the person cannot see; the reverse is reported (502, or the alert).
- Agents answer with the person's confirmation, as they delete.

Evidence:
- E20 (2026-12-09): Proton adds and updates invitations from both organizers server-side; two row shapes; the upgrade on answer; the web app's REPLY to a Proton organizer; alarms on an invitation written by `PUT …/personal`.
- E21 runs 1 to 3 (2026-12-10, 2026-12-11): drafts carry the REPLY to an external and a Proton organizer; `send/direct` is refused (400/2060) and not used.
- E21 "Google organizer" (2026-12-13): answers through MCP and a CalDAV save reached Google's guest list within seconds.
- E21 "End to end" (2026-12-12, 2026-12-13, with the Proton organizer): MCP and Thunderbird answers, one email per answer, none from Proton beside it, none for a repeat or a refusal; the series answer; the switch and `OPTIONS`; the alarms of both paths. Its F2 (a cancelled invitation was answered) and F4 (Thunderbird's decline adds `CREATED`) are fixed.

Deviations, chosen:
- **Thunderbird's "Do not send a response" still sends the reply** (E21 F1). Thunderbird sends the same PUT either way (its response mode NONE only skips its own iMIP message), so pcb cannot tell. pcb honours `SCHEDULE-AGENT=CLIENT` on the account's line, which another app may send; Thunderbird does not. `docs/thunderbird.md` says so.
- The alarms differ by path: a calendar app's answer writes what it sent (on an invitation without a reminder, Thunderbird sends none), an agent's answer follows Proton's rule.

Not done:
- Organising meetings with attendees from a calendar app (invitations, updates, cancellations, CalDAV scheduling): phase 3, its own design (https://github.com/Barben360/proton-calendar-bridge/issues/125). The live check of `SCHEDULE-AGENT=CLIENT` on organised meetings moves there (E21 F3).
- Answering one occurrence; delegation; counter-proposals; invitations forwarded from another address.
- Reading the mailbox: Proton applies organizers' updates and attendees' replies itself (E20 15.5), so design §6.6 is not built.
- Keeping an invitation's alarms when its organizer updates it: Proton drops them (E20 F1, https://github.com/Barben360/proton-calendar-bridge/issues/132, the author's decision).
- The `Comment` in the attendees PUT (its shape is unmeasured), a PGP/MIME organizer live, and Thunderbird itself answering a Google invitation (the external organizer end to end passed through MCP and a CalDAV save, E21 "Google organizer"; Proton adds the test account's Google invitations unreliably): `spec/OPEN.md`.

Consequences and limits:
- pcb now sends email in the person's name, only as the result of the person's own answer, at most one per answer, retries included.
- An answer whose status write keeps failing leaves the organizer told and Proton not: the alert carries the gap until it is written, dropped or the switch is off. Restoring an older `answers.sealed` is outside the exactly-once rule.
- Cost if wrong: `internal/proton/mail`, the answer engine in `internal/service` (`answers*.go`, `answerplan.go`, `answerloop.go`), the switch in ctl, CLI, `pcb-ui` and MCP; turning the switch off returns pcb to phase 1.
