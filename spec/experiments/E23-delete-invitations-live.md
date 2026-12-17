# E23 — Deleting an invitation (live)

Live check of decision 0028 (`spec/decisions/0028-delete-invitations.md`, issue https://github.com/Barben360/proton-calendar-bridge/issues/162).

## Question

Does deleting an invitation through pcb do what 0028 says against the real Proton, and does Proton or pcb bring the event back when its organizer changes it later?

## Current conclusion

**Yes, and a deleted invitation stays deleted.** Measured on 2026-12-17 on the test account, with a Google Calendar organizer, pcb built from the branch, one login (a second call after its CAPTCHA). The delete's own code changed twice during the run (the review's findings on two invited addresses, unfinished answers and all-day events); the last two declines are from the final build.

## Results

| Step | Result |
|---|---|
| Answers off: nine invitations left by E22, most of them cancelled, through MCP | deleted, `declined: false`, no activity, no email |
| Answers off: an invitation still to come, by a CalDAV DELETE with `If-Match` | 204, then 404; Google still shows it unanswered |
| Answers on: a series sent to an alias, by CalDAV | 204 in 9.5 s, the email included; declined in Google's guest list, as the alias, 6 s after the email left |
| Answers on: an event sent to an alias, and a direct one, through MCP | `declined: true`, both gone |
| The organizer then moves all four events | none came back, in seven minutes of passes |
| Control: two new invitations after those moves, one to the alias and one direct | both added within about a minute, so the moves had been read; the direct one, not deleted, followed its own move |
| The final build: both controls deleted, the direct one by CalDAV, the other through MCP | both declined in Google's guest list |

## What else it showed

- **Google resets the answer when the organizer moves the event**, a deleted one included: the guest is unanswered again in Google, and pcb, whose event is gone, says nothing. As in Proton's apps.
- **A new login reads the alias emails again.** The logout forgets which events pcb added, so turning the aliases switch on after it added again, from the old emails, events deleted before (cancelled ones too). Only a logout does this.

## Not checked

A Proton organizer (it needs the second account, which pcb never signs in to), the failures after the email left, two invited addresses, `Schedule-Reply: F` and the compatibility URLs: all covered by tests against the fake.
