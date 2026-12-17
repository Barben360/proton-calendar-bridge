# E22 — Invitations sent to a SimpleLogin alias (live)

Last step of the alias design (`spec/designs/2026-12-16-alias-invitations-design.md`, §8 phase 4; plan `spec/plans/2026-12-16-alias-invitations.md`, Task 9; issue https://github.com/Barben360/proton-calendar-bridge/issues/153). What was measured before building is in the design's §9.

## Question

With the aliases switch on, does `pcb serve` as built add the events an alias is invited to, follow their organizer and answer as the alias, against the real Proton, SimpleLogin's hosted service, a Google Calendar organizer and a Proton one?

## Current conclusion

**Yes, for everything tried.** Measured on 2026-12-17 on the test account, pcb built from the pull request, one login (a second call after its CAPTCHA). Three things came out of it:

- **An answer can land in the organizer's spam folder.** One of the six answers sent to Google as the alias did (Gmail); the same answer sent again arrived. pcb cannot see it: the email left and nothing bounced. Documented in `docs/thunderbird.md`.
- **F1, fixed.** When the time a pass gives to the emails ran out in the middle of one, pcb logged that email as unreadable and counted a failed try. It went on by itself at the next pass.
- **F2, fixed.** A cancelled invitation was still `unanswered` in the agents' lists, direct invitations included.

## Results

| Step | Result |
|---|---|
| Switch on, with a backlog | some 20 emails of the day before, from both organizers, applied in their order within three passes: events added, renamed, moved, cancelled, dates of series changed and cancelled |
| An invitation sent before the switch, two after | added; the later ones in about a minute |
| Google: one date of a series moved, one cancelled | both applied to that date only |
| Google: the title changed after an answer | applied, the answer kept |
| Google: the event moved after an answer | applied, the answer reset, as in Google |
| Google: a whole series cancelled | the series and its changed dates are `CANCELLED` |
| Proton's web app on that series | shown as cancelled, nothing broken (read by the author) |
| Answer through MCP, answers switch off | refused, `pcb:answers-off`, nothing sent |
| Answers through MCP to Google, with and without a comment | accepted, maybe, declined: in Google's guest list 7 to 18 s after the call, as the alias; one of the five in the spam folder (above) |
| Answer from Thunderbird to Google | accepted, as the alias, 12 s after pcb sent it |
| What the organizer receives | the source of the email does not hold the account's address (read by the author). pcb's copy in Sent has no display name and the reverse alias as its only recipient |
| A Proton organizer invites the alias | added by itself; accepted through MCP, seen as accepted by the organizer; then moved and cancelled: both applied |
| The account's Proton address invited too, to an event pcb had added | Proton updated the same event: no second one. It applied the organizer's next move itself; pcb ignored the alias's copy and said so; the answer left from the Proton address, and Google showed it there |
| A cancelled invitation answered (a direct one) | refused, nothing sent |
| `calendar-user-address-set` | holds the account's address and the alias |

## Not measured

- A forged sender (known from SimpleLogin's source only), an organizer whose email has no `Reply-To` (Outlook), two aliases invited to one event.
- A single date of a series deleted in Proton's apps, then a change by the organizer.
- Thunderbird with the aliases switch on and the answers switch off.

## Method

`pcb serve` on a loopback port of its own, through `scripts/live/run.sh`. The agent made the Google organizer's changes and read its guest list through the Google Calendar connector; the author used Thunderbird, the Proton organizer's account, Proton's web app and the Google organizer's mailbox. The events were read through MCP. No address, title of a real event or Proton ID is recorded here.
