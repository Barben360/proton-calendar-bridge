# E24 — What Proton takes from pcb as an organizer

Part E24a of the phase 3 design (`spec/designs/2026-12-20-invites-design.md`, §13; issue https://github.com/Barben360/proton-calendar-bridge/issues/170), run before 3c is built. Procedure: `spec/HUMAN-CHECKS.md`, step 18. E24b (the calendar apps, Outlook) comes with 3c.

## Question

Does a third-party session (`x-pm-appversion: Other`) get what the web app gets when it organises: the event, one email to all guests, then the guests with the Proton ones linked? Does a Proton guest need `X-PM-SESSION-KEY`? Do answers come back? What do the key lookup and `busy-schedule` answer?

## Current conclusion

**Measured live on 2026-12-23. The design's order holds; one bug found and fixed (F1), one part of the email dropped, one feature of §10 not available for the guest tested.**

- **The order of §7.1 works**: create without guests, one REQUEST, then the guests with `AddedProtonAttendees`: 200/1000 at each step, three meetings out of three.
- **`X-PM-SESSION-KEY` is not needed** (one meeting without it): the Proton guest had the meeting in its calendar, readable, before any click, and its answer came back. Design §7.3: left out for everyone.
- **A guest's token must be computed from Proton's canonical address** (F1).
- **Answers** reach the row on the server within seconds, from both guests, once the token is right.
- **CANCEL without `STATUS:CANCELLED`** is understood by both: Google Calendar removes the meeting, Proton keeps it marked cancelled.
- **`busy-schedule`** answers 200/1000 to this session, but `IsDataAccessible` false for the Proton guest, before and after it had three accepted meetings.

| # | Finding | State |
|---|---|---|
| F1 | `X-PM-TOKEN` computed from the lowercased address: Proton takes the meeting (200) and never applies the answer of a guest whose canonical address differs (here a Gmail address with a dot) | Fixed for invitations: `mail.CanonicalEmails` (`GET /core/v4/addresses/canonical`). Not a bug for invitations received on an alias (code read 2026-12-23): `internal/service/aliasplan.go` computes tokens from the lowercased address, but writes the same one on the `ATTENDEE` line and on the row, and pcb only ever matches one against the other; the guests' answers go to the organizer, so Proton has none to match on that copy |
| F2 | A Proton address that does not exist answers 422, code **33102**; a domain that does not exist answers 200/1000, no key, as any external address | `mail.ErrUnreachable` covers the first (any lasting 4xx). Narrowing it to this code is left to 3c. pcb cannot warn about the second |

## Results (2026-12-23, UTC)

The agent played both guests in Chrome at the author's request; the author did every sign-in and the CAPTCHA. Two logins (18.0, and its resume after the CAPTCHA). One-hour meetings at 10:00 Europe/Paris, one Proton guest, one external (Gmail) guest. Statuses are [Proton guest, external guest]: 0 needs action, 3 accepted.

| Meeting | Row | Session key in the email | Token from | Sent |
|---|---|---|---|---|
| `key` | `c7c3eff2b24e` | yes | the lowercased address | 21:03 |
| `nokey` | `31a10aa86db5` | no | the lowercased address | 21:03 |
| `canon` | `a65b5b6a2cbd` | yes | the canonical address | 21:09 |

**Rendering.** External guest: one email per meeting, in the inbox, Gmail's card with title, time, place, guests and answer buttons; `key` and `nokey` seen in Google Calendar before any click (not looked at for `canon`). Proton guest: one email per meeting; all three in its calendar before any click, with title, time, place, note, organizer and answer buttons; Proton Mail's card complete (seen before the answer on `key`, after it on `nokey`).

**Answers.**

| Who, from where | Meeting | Row |
|---|---|---|
| External, Gmail's card | `key`, `nokey` | replies in the organizer's inbox at 21:06:00 and 21:06:02; **never applied**: [0, 0] at 21:11:20, external still 0 at 21:15:52 |
| External, Gmail's card | `canon` | [0, 3], row changed at 21:10:37 |
| Proton, its calendar | `nokey` | [3, 0], row changed at 21:13:35 |
| Proton, its calendar | `canon` | [3, 3], row changed at 21:13:55 |
| Proton, Proton Mail's card | `key` | [3, 0], row changed at 21:14:50 |

The canonical lookup said the external guest's address differs from its lowercased form, and the Proton guest's does not, which is why only the external guest's answers were lost. In E20 15.5 the same external guest's answer to a meeting made in the web app was applied. The Proton guest sees the other guests' answers too: one accepted on `canon`, none on `nokey`.

**Cancel** (21:16, all three): CANCEL sent 200/1000, row deleted 200/1000. External guest: one email per meeting, "event cancelled" on the card opened (`canon`), the three gone from Google Calendar. Proton guest: one email per meeting, "this event was cancelled" on the card opened (`canon`), the three kept in its calendar, struck through (`nokey` opened: marked cancelled).

**Not measured:** `RemovedAttendeeAddresses`, updates, series and occurrences, a guest whose Proton address has a canonical form of its own, `busy-schedule` for another Proton user than this one.
