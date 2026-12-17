# Invitations received on an email alias — design

- **Date**: 2026-12-16
- **Issue**: https://github.com/Barben360/proton-calendar-bridge/issues/153
- **Status**: approved by the author, 2026-12-16; amended the same day with the results of phase 0 (§9); built, and checked live on 2026-12-17 (`spec/experiments/E22-alias-invitations-live.md`)
- **Amends once built**: decision 0025 ("Reading the mailbox" and "invitations forwarded from another address", both under *Not done*), the rule of `2026-12-09-invitations-design.md` §4 ("New invitations reach the calendar through Proton's own setting, never through pcb"), `docs/security.md` ("pcb reads no message but the reply it wrote itself")

Marks: **[author]** decided by the author; **[call]** the agent's call, open to correction; **[live]** measured on 2026-12-16 on the test account (§9); **[source]** read in SimpleLogin's public code, not measured.

## 1. Why

Someone invites `alias@example.org`, a SimpleLogin alias that forwards to the person's Proton mailbox. The email arrives, the event never reaches Proton Calendar, and so never reaches pcb's clients. Proton matches the guest against the account's own addresses, and its web app refuses to answer such an invitation.

**Success**: with the switch on, an invitation sent to an alias behaves in the calendar like one sent to the Proton address: it appears, follows the organizer's changes, and can be answered, the organizer seeing the alias only.

## 2. Goals and limits

Goals:
- add, update and cancel the events of invitations forwarded by SimpleLogin, without the person doing anything **[author]**;
- answer them from a calendar app or an agent, as the alias;
- never show the organizer the Proton address;
- off by default, per account **[author]**; off, pcb reads no mail.

Non-goals:
- other forwarding services (addy.io, Firefox Relay, plain forwards) and self-hosted SimpleLogin: they lack Proton's own "this comes from SimpleLogin" mark (§4.2);
- organising a meeting as an alias;
- answering one occurrence of a series (as decision 0025);
- forwarded emails SimpleLogin encrypts with a PGP key: the calendar file is not listed as an attachment.

What would make it a failure even if it works: an email read that is not a forwarded invitation; an event changed by someone who is not its organizer; an event the person deleted coming back while the switch stays on; the Proton address in a reply. The limits accepted in §4.3 (who sends first, forged senders) and §5.2 (one date deleted alone) are known.

## 3. Approaches

| | What | Trade-off |
|---|---|---|
| A | The person saves the `.ics` into a calendar app | Small; no answer, no updates |
| B | An agent adds the invitation on request | Medium; mail read on demand only; a moved meeting stays at its old time |
| **C** | Automatic, behind a switch | Large; reads calendar emails continuously; the only one that stays correct |

**C [author, 2026-12-16]**. Proton never applies the organizer's changes to these events [live: a direct invitation moved 6 s after the email, the alias one never]. It does one thing, a harmful one: it deletes the changed dates of a series when the series is renumbered (§5.2).

Inside C, how pcb learns of new emails:
- **The message list, filtered, after each sync pass [call].** One call when nothing is new, a position in time to remember, nothing to replay.
- The account's event feed, as Proton Mail Bridge does. It reports every mail action (reads, moves, labels), all irrelevant here.

## 4. Reading the mail

### 4.1 Which emails

After a sync pass that got through, and at most once a minute **[call]**:
1. `GET /mail/v4/messages` with `LabelID=15` (all mail but Spam and Trash), `Attachments=1`, `Begin` = the last position minus 10 minutes, oldest first, every page by `Page` and `PageSize` (`Limit` is ignored) [live].
2. Keep a message when its metadata says `Sender.IsSimpleLogin` = 1 [live] **and** `AttachmentInfo` lists `text/calendar` or `application/ics` [live].
3. Skip one whose ID was already handled.
4. Read that message (`GET /mail/v4/messages/{id}`) for its header and attachment list, then download and decrypt its calendar attachment, at most 1 MiB. The body is in the answer, encrypted: pcb never decrypts it.

When the switch is turned on, the first reading starts 30 days back **[call]**. Only events not over yet are added.

Nothing of any other message is kept or logged: metadata of the page is dropped as soon as it is filtered.

### 4.2 What is trusted

`Sender.IsSimpleLogin` is computed by Proton. The `X-SimpleLogin-*` headers are read only on such a message: SimpleLogin writes them.

| Field | Used for |
|---|---|
| `X-SimpleLogin-Envelope-To` | the alias; must be an `ATTENDEE` of a `REQUEST` |
| `Reply-To`; without one, `From`, when `X-SimpleLogin-Original-From` is there and is another address | the reverse alias: where an answer goes. SimpleLogin puts it in `From` in the sender's place always, and in `Reply-To` only for a sender who set one [source] |
| `X-SimpleLogin-Original-From`, else `From` | who sent it (§4.3). Never written to: it is the organizer's real address [live] |

The email is ignored, with its reason in the activity list, when:
- the alias header is missing, or one of the four headers comes twice: which one SimpleLogin wrote is then unknown. It drops those a sender puts before it writes its own [source], so this is a safeguard;
- the alias is not an attendee of a `REQUEST`. A `CANCEL` need not name it: Google sends some with no attendee at all [live]. It is matched on the record's UID, alias and organizer;
- one of the account's own addresses is an attendee too: Proton handles it;
- the calendar file does not parse, or is not `METHOD:REQUEST` or `CANCEL`.

An email the listing itself leaves out (§4.1 and the flags of §4.3) has no line there: pcb never opens it.

No reverse alias in either header, or one equal to the organizer's or the original sender's address, does not stop the event; it makes it unanswerable (§6).

### 4.3 What anybody can do

Anyone who knows an alias can make an event appear, as anyone who knows the Proton address can today. They can do no more:
- an update or cancellation is applied only to an event pcb added itself, for the same `ORGANIZER` and the same alias, **and from a known sender**: the `ORGANIZER`'s own address or, until an email from there arrives, the one whose email added the event **[call]**. `ORGANIZER` alone proves nothing, as any other guest holds the file and could move the meeting. The first sender counts because a shared calendar or a booking tool does not send from the `ORGANIZER`'s address. Nothing checks that it is the organizer's (the accepted limit below). An update from anyone else (an assistant, say) is ignored and shown in the activity list;
- an email from the `ORGANIZER`'s address for the same event and alias ends the first sender's trust when its turn comes among the event's emails, whether or not it changes anything: the record then trusts the organizer alone, and answers go to that email's reverse alias. Without one, the first sender's is forgotten and the event is unanswerable (§6) until the organizer gives one; a reverse alias the organizer gave before is kept;
- any other email replaces the stored reverse alias only when it passes the check above and is applied;
- an email sent to another alias of the person, for an event of the same organizer that names the record's alias among its guests too, is a copy: it changes nothing and has no line in the activity list. Once the file no longer names the record's alias, it is ignored with its line;
- **accepted limit: the first sender**. Another guest can be the one whose email adds the event: it takes the event's file, the alias, and an email that arrives before the organizer's own. Until an email from the `ORGANIZER`'s address arrives, pcb trusts that address to change or cancel the event, and the answers go to the reverse alias of that email. `docs/security.md` says so;
- a message Proton flags as phishing or failing DMARC is ignored. Its automatic **spam** flag does not count while the message is outside Spam: a genuine Google cancellation carried it in the inbox [live]. Also ignored: one whose subject SimpleLogin starts with `[Possible phishing attempt]`. The listing leaves both out, without a line in the activity list;
- **accepted limit [author]**: SimpleLogin quarantines or marks a forged sender whose domain publishes a DMARC policy, and forwards the others unmarked [source]. A forged change from a domain without DMARC therefore cannot be told from a real one, and can also redirect the answers, as its reverse alias is stored. `docs/security.md` says so;
- an email whose UID is already in the calendar without pcb having added it changes nothing;
- at most 20 new events an hour per account **[call]**; the rest wait for the next hour.

## 5. The event in Proton Calendar

### 5.1 The record

A sealed per-account file, `aliases.sealed`, beside `answers.sealed`: the position in time, the IDs handled in the last 10 minutes before it, the emails to try again, and one record per event, written before the event is added so that a crash in between loses nothing: calendar, UID, alias, reverse alias, organizer, first sender, the person's last answer and its time, latest `SEQUENCE` and `DTSTAMP`, per occurrence too, and whether the person deleted it. A record goes 30 days after the event's last occurrence, at a reading, so only while the switch is on; that of a series without an end stays. Turning the switch off keeps the file, `pcb logout` deletes it.

`pcb logout` also turns the switch off, as it does the answers switch. The first reading with no file (a first use, or after a logout) looks 30 days back, and it alone may adopt an event already in the calendar whose organizer and alias match the email's, and only from the organizer's own address **[call]**: any other guest holds the file too, and would receive the later answers. An event a booking tool sent is therefore not taken up again after a logout. Known limit: what the person deleted in those 30 days comes back then, its mark being gone with the file.

### 5.2 Writing

Through `events/sync`, as pcb's other events, into the account's default calendar; without one, the first writable calendar **[call]**. The event carries the organizer, every attendee with its token, `IsOrganizer: 0`, and the calendar's default alarms (`Notifications: null`, kept as such by Proton) [live].

| Email | Effect |
|---|---|
| `REQUEST`, unknown UID | the event is added, answer "none yet" or the one the file carries for the alias |
| `REQUEST`, newer | the organizer's content replaces the old; color, notes and alarms the person set are kept |
| `REQUEST` with `RECURRENCE-ID` | that occurrence is added or replaced |
| `CANCEL` | `STATUS:CANCELLED` and the `SEQUENCE` on the stored event, whose attendees and content are kept (the file may carry none), as Proton does for direct invitations (E20). For a whole series, on its changed dates too: Google sends one `CANCEL` and does not name them [live] |
| `CANCEL` with `RECURRENCE-ID` | the same on that occurrence, added from the series if no row holds it |
| older or equal | nothing |

**A newer `REQUEST` for a whole series**: the occurrences in the file are written; the other single occurrences already stored are kept if the series' start, end and rule did not change, removed if they did, as for a direct invitation (E20 15.7). A date the organizer excludes (`EXDATE`) is not such a change: that date goes, the others and the answer stay **[call]**. Proton refuses an occurrence whose `SEQUENCE` is below its series', so a kept one is raised.

What Google sends [live]: after a change of title, the series with its `SEQUENCE` unchanged, then each changed date again; after a change of time, a `CANCEL` of each changed date, then the series with a higher `SEQUENCE`, which may be below that of the dates just cancelled. So the `SEQUENCE` is compared per occurrence, never across them.

**Proton deletes the changed dates by itself [live].** When a `REQUEST` for the series arrives with a higher `SEQUENCE`, its server removes every changed-date row within seconds and leaves the series' row as it was. With Google this is what pcb would do. For an organizer that raises the `SEQUENCE` without moving the series, pcb puts the dates back: the record keeps the calendar file of each changed date. A changed-date row that is gone while the series' row is there is therefore never read as the person's deletion. The record, not the row, holds the organizer's `SEQUENCE`, and the reply uses the record's.

**One date of a series the person is not invited to as a whole**: added as that single occurrence, visible but not answerable, as pcb does today for a direct one (`pcb:invitation-occurrence`). It is kept as the series' changed date when the series arrives [live: Proton accepts both, in that order]. Such an event has no series row: its deletion by the person is remembered for that date only, and an invitation to the series still adds it.

"Newer" is a higher `SEQUENCE`, or the same one with a later `DTSTAMP` (RFC 5546 §2.1.5).

**Emails handled late.** An email whose write failed, or whose confirmation was lost, is tried again before any later email of the same event; the other events go on **[call]**. A series has moved when it differs from what the record last confirmed, not from the row, so the retry of a move Proton did apply is still the move. Emails can also arrive out of order by themselves: the record keeps the `DTSTAMP` of the series' last move or whole cancellation: a date's email written before it is ignored, a series' email spares the dates written after it, and a date the move dropped is compared with that time only. Each version says whether it was ever seen in Proton, so one whose write failed is never taken for a deletion by the person. An email that cannot be read holds back the later ones for its first attempts, because nothing is known of its event yet **[call]**. Accepted limits: an organizer whose `DTSTAMP` does not grow from one email to the next; a first request that arrives after the series' move, or a rename that arrives before it, with a date changed in between.

**The answer on an update [call].** The update's `PARTSTAT` for the alias is taken. When it says `NEEDS-ACTION`, an earlier answer is kept if the start, the end and the rule did not change, and reset if they did, as Proton resets a direct invitation (E20 15.1). Google does the same itself: `ACCEPTED` after a change of title, `NEEDS-ACTION` after a change of time [live]. An update written (`DTSTAMP`) before the person's last answer never changes that answer.

**An event the person deleted** stays deleted: when the event's row (for a series, the series' own) is gone, pcb looks for its UID in the account's other calendars. The other calendars are read from Proton, not from the cache: a move made a moment ago counts. Found, it was moved, and the record follows it. Not found, the record is marked and later emails for it are ignored. An event without a record is looked for there too, before it is added: one a pass could not read would be added twice. A calendar that cannot be read makes the email wait, as any failed reading. One date deleted alone, while its series stays, is not remembered, since Proton deletes such rows by itself: the organizer's next change to the series or to that date can bring it back, and a changed date whose row goes within 10 minutes of the series' email is put back at the next passes. One date moved alone, while its series stays, is left where the person put it: the organizer's later changes to that date are not applied, and the activity list says so **[call]**.

An email whose write fails is tried again at the next passes, with the answers' delays (30 s, 2 min, 10 min, hourly). A failed write holds back the later emails of the same event only. What Proton refuses is not sent twice; what still fails after 7 days and 6 attempts is given up, with a line in the activity list **[call]**. The listing goes on where it stopped, at most 1,000 messages a call.

## 6. Answering

Needs the **answers** switch too **[call]**: one switch reads mail, the other sends it. Both paths of decision 0025 work, the calendar app's `PUT` and `invitation_respond`, with their confirmations, refusals, rate and exactly-once steps. Three things change for an answer given as the alias of the event's record:

| | Direct invitation | Alias |
|---|---|---|
| Identity in the reply's `ATTENDEE` | the Proton address | the alias |
| Email | from that address to the organizer | from the mailbox's address (the one the forwarded email arrived at) to the reverse alias [live] |
| Recording the status | `PUT …/attendees/{id}` | the event rewritten through `events/sync`: the `PUT` is refused, 422/2501 [live] |

- **The alias is "own" for its event only** **[call]**: the code that asks "is this address the account's?" (`ownAddresses`) gets the record's alias for that UID, whatever the aliases switch says: turned off, the event stays the person's. While the switch is on, the principal's `calendar-user-address-set` lists the aliases of the live records, so that Thunderbird recognises the person among the guests.
- **The account's own address invited too**: an answer given from it is a direct one, whatever the record and the aliases switch say. When both could answer, the own address does **[call]**. An answer as the alias never leaves directly.
- **Before sending**, pcb checks that neither the reply's calendar file, its text, nor its subject holds any of the account's addresses, the login address included, percent-encoded or not. Left out of the check, as every reply repeats them: the UID, the organizer's address and the alias, with a `CN` or `EMAIL` that is that same address, unless it is one of the account's. If one is found, nothing is sent and the answer is refused for good (`pcb:reply-not-sent`).
- **The reply**: its `SEQUENCE` is the record's, or the row's when that is higher and the row has other times than the record; its sender has no display name, which would be the person's; the keys asked for are the reverse alias's, so it is never encrypted end to end to the organizer.
- **No usable reverse alias**: refused 403 `pcb:alias-no-reply`, "this invitation can only be answered from its email".
- **An organizer's change that arrives while an answer is unfinished** is applied at once **[call]**: an answer can be retried for hours, and the event must not stay at its old time. The answer then ends by today's rule for direct invitations (`standing`, dropped when the `SEQUENCE` rose), extended to a move that leaves the `SEQUENCE` unchanged. If its email may have left, the activity list says that the organizer may hold an answer to the earlier version.
- **The aliases switch off**: the events left behind are no longer answerable as the alias, 403 `pcb:aliases-off`, since their time may be out of date, and their aliases leave `calendar-user-address-set` **[call]**. An answer already begun finishes.

Where the answer does not show: Proton's web app still says the address is not a participant, and shows no answer buttons. The "Yes" link of a Google email tells Google, not pcb; the answer reaches the calendar with the organizer's next update at best.

## 7. What the person sees

- `pcb account aliases on|off`, the `aliases` field of `pcb account list --json` and its `ALIASES` column, ctl `POST /v2/accounts/{id}/aliases`. Turning it on needs Proton to allow mail, else exit 10, as the answers switch.
- pcb-ui, **Invitations** block, under Proton's own setting:

```
│ Add invitations sent to my SimpleLogin aliases          ( o)  │
│ pcb reads the calendar emails SimpleLogin forwards to you,    │
│ and no other, to add these events and keep them up to date.   │
```

- Recent activity: added, updated, cancelled, ignored with its reason. Titles are shown there, cut at 300 characters, never logged.
- An alert, `alias-mail-unread`, a warning when the mail could not be read, or `aliases.sealed` read or written, for an hour, because events may be out of date. One alert, whose fix follows the last reading: for the mail, log in, then wait or turn the switch off; for the file, upgrade pcb, repair the permissions or, for a damaged file only, restore it or log out, log in and turn the switch on again. pcb-ui notifies it.
- `docs/security.md` says which emails are read; `docs/commands.md`, `docs/desktop.md` and `docs/thunderbird.md` say what works and what does not.

Turning the switch off stops reading at once. The events stay, no longer updated; the records are kept, so that turning it on again resumes **[call]**.

## 8. Building it

Each phase is one pull request, after phase 0.

| Phase | Content |
|---|---|
| 0 (done) | Live, on the test account: the list's filters, flags and `AttachmentInfo`; a forged sender through SimpleLogin; an invitation to one date only; a series, one moved and one cancelled occurrence; a Proton organizer; an update after an answer (what `PARTSTAT` Google sends); the default alarms; whether a cancellation shows in Proton's apps |
| 1 | `internal/proton/mail`: list, read, decrypt. `aliases.sealed`. Fake Proton: messages and attachments |
| 2 | Adding, updating, cancelling; the switch in the CLI and ctl; the alert |
| 3 | Answering |
| 4 | pcb-ui, docs, decision record, then a live check of the whole with Google and Thunderbird |

The switch is hidden from the CLI's help and from pcb-ui until phase 4 **[call]**.

**Stop and come back to the author** (none of these happened) if phase 0 shows that the list does not name the attachment types (pcb would have to open every email with an attachment from SimpleLogin), that forged senders get through unmarked, or that a series cannot be written faithfully.

Tests run against the fake Proton. Each row and rule of §5.2, each refusal of §4 and §6 and each failure named in §2 has a test that fails without it. The exactly-once restart tests of the answers also run on an alias event.

## 9. Phase 0 results

On 2026-12-16, on the test account, with Google Calendar as the organizer and SimpleLogin's hosted service.

| Question | Result |
|---|---|
| The list's filters | `LabelID`, `Attachments`, `Begin`, `Sort` and `Desc` work with pcb's client identity; `AttachmentInfo` names `text/calendar` and `application/ics` on every forwarded invitation |
| A series, a moved date, a cancelled date | each written and read back as the organizer sent it |
| One date alone, then the series | both accepted |
| A whole series changed after its dates | written; Proton deletes the changed dates on a higher `SEQUENCE` (§5.2) |
| Answering | `accepted` on a single event and on a series reached Google; the series' answer covers its moved date |
| The answer after an update | `ACCEPTED` after a change of title, `NEEDS-ACTION` after a change of time |
| Cancellation | Proton applies none of them to an alias event, for a date, a series or a single event; pcb's `STATUS:CANCELLED` is accepted |
| Default alarms | `null` is accepted and kept |
| A Proton organizer | same headers, one `text/calendar` attachment, the organizer as sender; the event is written, and the organizer's calendar shows the alias as accepted. Its move arrives as a `REQUEST` with a higher `SEQUENCE` and `NEEDS-ACTION`; Proton leaves the stored event at its old time. Its file carries `X-PM-SESSION-KEY` and the guest's `X-PM-TOKEN`: the first is never stored, the second computed again |

Moved to the live check of phase 4 (E22): how Proton's apps show a cancelled alias event. Still not measured: a forged sender (known from SimpleLogin's source only).
