# 0028: Deleting an invitation

- **Date**: 2026-12-17
- **Decided by**: author (that it is allowed, and the table below); the agent's calls are marked [call]
- **Status**: accepted, built, checked live (`spec/experiments/E23-delete-invitations-live.md`); amends 0025 and `spec/designs/2026-12-09-invitations-design.md` §6.3, which refused it

0025 refused the DELETE of someone else's invitation (`pcb:invitation`): declining was the answer. That left cancelled invitations, which cannot be answered either, in the calendar for good, and was an agent's call the author found too strict.

| Invitation | On delete |
|---|---|
| Cancelled, already declined or over | Deleted, nothing sent |
| Still to come, answers switch on | Declined to the organizer, then deleted |
| Still to come, answers switch off | Deleted, the organizer is not told |

This is RFC 6638 §3.2.2.3: where the server does the scheduling, removing an attendee's copy declines it. The answers switch is what makes pcb that server (`calendar-auto-schedule`), so:

- On the compatibility URLs, where scheduling is never advertised, pcb sends nothing: the app tells the organizer itself.
- `Schedule-Reply: F` (RFC 6638 §8.1) is honoured: nothing is sent.

How [call]:

- **The decline is an answer like any other** (0025): same email, same record in `answers.sealed`, at most once, same refusals. The status is recorded before the delete, so a delete that then fails leaves a declined event, and deleting again sends nothing (unless another invited address of the account had accepted too: that one then declines).
- **A decline that fails keeps the event** (502 `pcb:reply-not-sent` and the others): deleting it in silence would be what the switch promises not to do. The way out is the switch, or Proton's web app.
- **An invitation pcb cannot answer at all is only deleted**: no address of the account among the guests, its key locked, an alias whose switch is off or that has no reverse alias, or a reply that would show the account's address to the organizer.
- **The organizer changes the event while the decline leaves**: 412, the event stays, since it asks for an answer again.
- **Invited on several addresses**: the one the organizer counts on most declines (accepted or maybe, then unanswered), in one email. Once one has declined, the others count only if they accepted or said maybe: pcb answers from one address, so the others usually stay unanswered.
- **An answer that left but is not recorded yet counts**: an invitation Proton still shows as declined is declined again when the person accepted it since.
- **"Over" is the end of the last occurrence**; an all-day or floating time, which names no instant, is over once it is everywhere (UTC-12). A decline a few hours late is harmless, a missing one is not.
- **Agents**: the person is asked about the email in the same question. Such a delete needs `respond` too, and `unconfirmed-respond` when nobody can be asked.

Not done: deleting one occurrence of a recurring invitation (still `pcb:invitation`), as answering one is not (0025).
