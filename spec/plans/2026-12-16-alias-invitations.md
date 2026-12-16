# Invitations received on an email alias: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** With an account's **aliases** switch on, an invitation SimpleLogin forwards to the Proton mailbox appears in Proton Calendar, follows the organizer's changes, and is answered as the alias.

**Architecture:** After a sync pass, pcb lists the new emails with attachments, keeps those Proton marks as coming from SimpleLogin with a calendar file, and reads them. A pure planner turns an email, the stored rows and a sealed record into `events/sync` operations; the existing write pipeline (`beginWrite`, `plan`, `execute`) sends and confirms them. Answers reuse the engine of decision 0025, with two differences: the email goes from the mailbox to the reverse alias, and the status is written through `events/sync`.

**Tech Stack:** Go; pcb's `api.Client`; go-proton-api types; gopenpgp; the fake Proton `internal/proton/protontest`; Fyne for pcb-ui.

**Spec:** `spec/designs/2026-12-16-alias-invitations-design.md`. Read with decision 0025 and `spec/designs/2026-12-09-invitations-design.md` §6.

## Global Constraints

- The switch is per account, in `state.json` (`aliases`), **off by default**. Off, pcb makes no `/mail/` call for aliases. `pcb logout` turns it off and deletes `aliases.sealed`.
- Turning it on needs `MailAvailable`, as the answers switch: else exit 10 and nothing is written.
- Hidden from the CLI help and absent from pcb-ui and the docs until PR 4.
- Read at most once a minute, after a pass that got through. `LabelID=15`, `Attachments=1`, `Begin` = position − 10 min, `Sort=Time`, `Desc=0`, `Page`/`PageSize=50`. First reading: 30 days back, only events not over yet.
- Only a message with `Sender.IsSimpleLogin` = 1 **and** `text/calendar` or `application/ics` in `AttachmentInfo` is opened. Its body is never decrypted. Calendar file: at most 1 MiB.
- Ignored by flag: `MessageFlagDMARCFail`, `MessageFlagPhishingAuto`, `MessageFlagPhishingManual`; by subject: prefix `[Possible phishing attempt]`. `MessageFlagSpamAuto` alone is **not** a reason.
- At most 20 new events an hour per account. Write retries: 30 s, 2 min, 10 min, then hourly (`answerBackoff`).
- "Newer" = higher `SEQUENCE`, or the same with a later `DTSTAMP`, compared **per occurrence**, never across them.
- Refusals: 403 `pcb:alias-no-reply`, 403 `pcb:aliases-off`. Alert: `alias-mail-unread`, warning, after one hour of failures.
- The account's addresses never leave: a reply whose calendar file, text or subject holds one is not sent.
- Titles and addresses are never logged. No address, Proton ID or host of the author in the repository.
- Never copy from ProtonMail/WebClients (GPL) or SimpleLogin (AGPL).
- Tests run on the fake and bite. `--json` changes are additive. Gitmoji subjects, squash merges. Gate before each PR: `make lint test` and `GOOS=windows go vet ./...`.

## Review Focus

1. **Proton deletes the changed dates of a series by itself**, possibly after pcb wrote them. They come back, and it is never taken for the person's deletion. Task 4, `TestAliasDatesDeletedByProtonComeBack`.
2. **pcb stops between adding the event and saving its record.** The next start neither duplicates nor orphans it. Task 4, `TestAliasCrashAfterSyncIsAdopted`.
3. **A recurrence Proton cannot store** (`RDATE`, an unsupported `RRULE`). The email is ignored once, with its reason, and the next emails go on. Task 3, `TestAliasUnwritableRecurrenceIgnored`.
4. **A genuine email carrying Proton's automatic spam flag.** It is applied. Task 1, `TestListForwardedKeepsSpamAuto`.
5. **An Outlook file**: a Windows time zone name, the alias in another case, `MAILTO:`. The event is added at the right time and the alias is found. Task 3, `TestAliasOutlookFile`.

## Files

| File | Responsibility |
|---|---|
| `internal/proton/mail/forwarded.go` (new) | listing and reading forwarded invitations |
| `internal/proton/protontest/forwarded.go` (new) | the fake's forwarded emails |
| `internal/store/sealedfile.go` (new) | the load, update and wipe shared by the two sealed logs |
| `internal/store/aliases.go` (new) | `aliases.sealed` |
| `internal/service/aliasplan.go` (new) | pure: email + rows + record → operations |
| `internal/service/aliases.go` (new) | the reading after a pass, retries, records |
| `internal/service/aliasanswer.go` (new) | an answer's route and its status writes |
| `internal/service/{serve,agenda,write,answers,answerplan,health,hub,local}.go` | hooks |
| `internal/ctl`, `internal/cli`, `internal/doctor`, `internal/ui` | switch, alert, window |

---

## PR 1 — Read forwarded invitations (phase 1)

### Task 1: Mail calls and the fake's forwarded emails

**Files:**
- Create: `internal/proton/mail/forwarded.go`, `forwarded_test.go`; `internal/proton/protontest/forwarded.go`
- Modify: `internal/proton/protontest/mail.go` (`serveMail` routes)

**Interfaces — produces:**
- `mail.Listed{ID string; Time time.Time}`
- `mail.ListForwarded(ctx, c *api.Client, begin time.Time) ([]Listed, error)`: every page, oldest first, filtered as the Global Constraints say.
- `mail.Forwarded{ID, AddressID, Alias, ReverseAlias, Sender string; Time time.Time; ICS []byte}`. `Alias` is `X-SimpleLogin-Envelope-To`, `ReverseAlias` is `Reply-To`, `Sender` is `X-SimpleLogin-Original-From`, else `From`. Bare addresses; `""` when absent.
- `mail.ReadForwarded(ctx, c, id string, keys map[string]*crypto.KeyRing) (Forwarded, error)`, `keys` by address ID.
- `mail.ErrMessageGone` (422/2501 or 404). `mail.ErrUnusable`: no alias header, no calendar file, over 1 MiB, or it does not decrypt; permanent.
- Fake: `ForwardedMail{Alias, ReverseAlias, Sender, Subject, ICS string; At time.Time; Flags int64; NotSimpleLogin, Spam bool; MIMEType string}` and `(*Fake).AddForwarded(username string, m ForwardedMail) (id string)`. The attachment is really encrypted to the user's address key. The list honours each query parameter, and refuses `Limit` with 400 so that a regression shows.

- [ ] **Step 1: Write the failing tests** (`forwarded_test.go`)
  - `TestListForwardedFilters`: among a SimpleLogin invitation, the same with `NotSimpleLogin`, one whose type is `application/pdf`, one in Spam and one older than `begin`, only the first is listed.
  - `TestListForwardedPagesOldestFirst`: 120 emails give 120 IDs in time order, in 3 requests.
  - `TestListForwardedIgnoresFlagged`: DMARC failure, phishing (both flags) and the subject prefix are each left out.
  - `TestListForwardedKeepsSpamAuto`: `MessageFlagSpamAuto` outside Spam is listed.
  - `TestReadForwarded`: the five fields and the exact ICS bytes; a display name in `Reply-To` is dropped.
  - `TestReadForwardedUnusable`: each cause of `ErrUnusable`; `TestReadForwardedGone`.
  - `TestReadForwardedNeverReadsBody`: a message whose body is garbage still reads.
- [ ] **Step 2: Run** `go test ./internal/proton/mail/ -run Forwarded`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement.** Parse the header with `net/mail.ReadMessage`; decrypt with `KeyRing.DecryptAttachment(crypto.NewPGPSplitMessage(keyPacket, data))`. Check the attachment's size before downloading it.
- [ ] **Step 4: Run again**, then `make lint test`. Expected: PASS.
- [ ] **Step 5: Commit** `✨ Read invitations forwarded by SimpleLogin`.

### Task 2: The sealed alias log

**Files:**
- Create: `internal/store/sealedfile.go`, `internal/store/aliases.go`, `aliases_test.go`
- Modify: `internal/store/answers.go` (on the shared code, same behaviour), `internal/service/local.go` (`NewLocal`, `Logout`), `internal/service/hub.go` (`abandonedState`, `Remove`), `internal/doctor/list.go` (0600)

**Interfaces — produces:**
- `sealedFile[T any]{path, lock, aad string; version int; sealer seal.Sealer}` with `load() (T, error)`, `update(ctx, fn func(*T) error, empty func(T) bool) error`, `wipe(ctx) error`.
- `store.NewAliases(stateDir string, s seal.Sealer) *Aliases` with `Load`, `Update`, `Wipe` as `Answers`; file `aliases.sealed`, lock `aliases.lock`, AAD `pcb-aliases/v1/` + sealer.
- ```go
  type AliasLog struct {
      Position time.Time            // zero: never read
      Handled  map[string]time.Time // message ID → its time
      Retries  []AliasRetry
      Added    []time.Time // new events of the last hour
      Events   []AliasEvent
  }
  type AliasRetry struct {
      MessageID string
      Attempts  int
      NextTry   time.Time
  }
  type AliasEvent struct {
      UID, CalendarID                     string
      Alias, ReverseAlias, MailboxID      string // MailboxID: the address ID the email arrived at
      Organizer, Sender                   string // Sender: whose email added the event
      Adding                              bool   // recorded, not yet seen in Proton
      Series                              *AliasVersion // nil: single dates only
      Dates                               map[int64]AliasVersion // by RECURRENCE-ID, unix seconds
      Digest                              string // ical.SharedSignedDigest of the series
      AnsweredAt, RestoreUntil, Ends      time.Time // Ends zero: no end
      Deleted                             bool
      DeletedDates                        []int64
  }
  type AliasVersion struct {
      Sequence  int
      Stamp     time.Time
      Cancelled bool
      ICS       []byte // the VEVENT as the organizer sent it; dates only
  }
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestAliasesRoundTrip`: every field survives; the file holds neither the alias nor the UID in clear.
  - `TestAliasesNotAnswers`: an `answers.sealed` renamed to `aliases.sealed` is refused with `seal.ErrCorrupt`.
  - `TestAliasesUpdateErrorWritesNothing`; `TestAliasesNewerVersionRefused`.
  - `TestLogoutWipesAliases`: the file is gone and `state.json` has no `aliases`.
  - `TestAbandonedStateKeepsAliases`: a directory holding `aliases.sealed` is not abandoned.
- [ ] **Step 2: Run** `go test ./internal/store/ ./internal/service/ -run 'Alias|Abandoned'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `Answers`' existing tests stay unchanged and green.
- [ ] **Step 4: Run again**, then the gate. Expected: PASS.
- [ ] **Step 5: Commit** `✨ Keep a sealed record of alias invitations`. Open PR 1.

---

## PR 2 — Add, update and cancel (phase 2)

### Task 3: The planner

**Files:**
- Create: `internal/service/aliasplan.go`, `aliasplan_test.go`

**Interfaces:**
- Consumes: `mail.Forwarded`, `store.AliasEvent`, `Group`, `Defaults`, `checkGroup`, `splitRows`, `sequence`, `ical.ParseLenient`, `ical.Patch`, `ical.IsSharedSignedChange`, `cards.Seal`.
- Produces:
  - `aliasMail{mail.Forwarded; Cancel bool; UID, Organizer string; In ical.Incoming}`
  - `readAliasMail(f mail.Forwarded, own func(string) bool) (aliasMail, error)`; a permanent refusal is an `aliasIgnored{Reason string}`.
  - `aliasPlan{Write WritePlan; Event store.AliasEvent; Kind store.ActivityKind; Reason string}`; `Event` is the record once `Write` is confirmed.
  - `planAliasMail(current Group, rec *store.AliasEvent, m aliasMail, adopt bool, d Defaults) (aliasPlan, error)`
  - `planAliasRestore(current Group, rec store.AliasEvent, d Defaults) (aliasPlan, error)`: the dates of `rec.Dates` no row holds, unless in `DeletedDates` or in the series' `EXDATE`.
  - `attendeeToken(uid, email string) string`: hex SHA-1 of UID + lower-case address, Proton's `X-PM-TOKEN`.
  - Activity kinds `alias-added`, `alias-updated`, `alias-cancelled`, `alias-ignored`.

**Reasons, exact:**

| Case | Text |
|---|---|
| the file does not parse, or another `METHOD` | `the email holds no invitation pcb can read` |
| the alias is not a guest of a `REQUEST` | `the alias is not among the guests` |
| one of the account's own addresses is a guest | `your Proton address is invited too: Proton adds it itself` |
| unknown sender | `sent by someone else than the organizer` |
| another organizer or alias than the record's | `it does not match the event in your calendar` |
| UID in the calendar, no record | `the event was already in your calendar` |
| recurrence outside Proton's subset | `Proton Calendar cannot store how it repeats` |
| over | `the event is over` |

Older or equal, a deleted event and a `CANCEL` of an unknown event are handled silently (`Kind` empty).

**Rules the tests pin** (design §4.3, §5.2):
- Operations: master first, then dates by `RECURRENCE-ID`, then deletes, in one `Sync`.
- Create: `IsOrganizer` 0, `Notifications` null, one attendee with its token per `ATTENDEE`, status from its `PARTSTAT`. Update: the row's colour and notifications are re-sent.
- The alias's status on an update: kept when `DTSTAMP` is before `AnsweredAt`; else the file's, except that `NEEDS-ACTION` keeps the row's when `IsSharedSignedChange` is false.
- A series `REQUEST`: the other stored dates are kept when the series' times and recurrence did not change, with their `SEQUENCE` raised to the series'; deleted otherwise. `RestoreUntil` becomes the email's time + 10 min when dates are kept.
- `CANCEL`: the stored content and attendees stay, `STATUS` and `SEQUENCE` change. Whole series: its dates too. A date no row holds is created from the series' content at that `RECURRENCE-ID`.

- [ ] **Step 1: Write the failing tests**, table-driven on real Google files from phase 0 with the addresses replaced by `example.org` ones:
  - `TestAliasRequestAdds`: one create, its attendees' tokens and statuses, notifications null, kind `alias-added`.
  - `TestAliasUpdateKeepsColourAndAlarms`; `TestAliasUpdateNewGuest` (an `ATTENDEE` added by the organizer is stored).
  - `TestAliasOlderOrEqualDoesNothing`: lower `SEQUENCE`; same `SEQUENCE` with an equal and an earlier `DTSTAMP`.
  - `TestAliasAnswerOnUpdate`: title change with `ACCEPTED`; title change with `NEEDS-ACTION` (kept); time change (reset); `DTSTAMP` before `AnsweredAt` (kept).
  - `TestAliasSeriesThenDate`, `TestAliasDateThenSeries`: two rows, and neither answers for the other's `SEQUENCE`.
  - `TestAliasSeriesMovedDropsDates`: Google's order, a `CANCEL` at `SEQUENCE` 2, then the series at 1. The series is applied, its dates deleted.
  - `TestAliasSeriesRenamedKeepsDates`: kept, raised to the series' `SEQUENCE`.
  - `TestAliasCancel`: single event, one date, a date without a row, a whole series with a moved date, and a file with no `ATTENDEE` (the stored guests stay).
  - `TestAliasWhoMayChange`: the first sender and the `ORGANIZER`'s address are accepted; another guest is ignored and the stored reverse alias is unchanged.
  - `TestAliasIgnoredReasons`: one case per row of the table above.
  - `TestAliasUnwritableRecurrenceIgnored`, `TestAliasOutlookFile`.
  - `TestAliasProtonFile`: a Proton organizer's file. No stored part holds `X-PM-SESSION-KEY`, and the guest has one `X-PM-TOKEN`, pcb's own.
  - `TestAliasRestore`: a missing date comes back; not when in `EXDATE` or `DeletedDates`.
  - `TestAliasAdopt`: a row without a record is adopted only with `adopt`, the same organizer and the alias among its guests.
- [ ] **Step 2: Run** `go test ./internal/service/ -run TestAlias`. Expected: FAIL.
- [ ] **Step 3: Implement** `aliasplan.go`. No I/O.
- [ ] **Step 4: Run again.** Expected: PASS.
- [ ] **Step 5: Commit** `✨ Plan the changes of an alias invitation`.

### Task 4: Reading after a sync pass

**Files:**
- Create: `internal/service/aliases.go`, `aliases_test.go`
- Modify: `internal/service/serve.go` (in `serveOn`'s pass, after `refreshInvites`), `internal/store/state.go` (`Aliases bool` with `json:"aliases,omitempty"`), `internal/service/answersview.go` (the kinds' texts), `internal/service/health.go`

**Interfaces:**
- Consumes: Tasks 1 to 3, `beginWrite`, `listRows`, `storeRows`, `read`, `plan`, `execute`, `calendar.UserSettings`.
- Produces:
  - `(l *Local) readAliases(ctx context.Context, v *live)`: does nothing when the switch is off or the last reading is under a minute old; bounded to one minute; never fails the pass.
  - `(l *Local) applyAliasMail(ctx, f mail.Forwarded, first bool) (store.ActivityKind, error)`
  - `Health.AliasesOn bool` (`aliases_on`) and `Health.AliasMailFailingSince *time.Time` (`alias_mail_failing_since`).
  - Activity texts: `Added from your alias`, `Updated by the organizer`, `Cancelled by the organizer`, `Ignored: <reason>`.

**Order, per email:** save the record (`Adding`, for a new UID) → `execute` → save the record as planned, the ID in `Handled`, the activity. Emails run oldest first, after the due retries. A failed write goes to `Retries`; the next email goes on. `Position` moves to the last listed time once every email is handled or in `Retries`. `ErrMessageGone` and `ErrUnusable` count as handled.

**The person's deletion:** when an email finds no row for a record that is not `Adding`, pcb looks for the UID in the account's other calendars (cache). Found, `CalendarID` follows it. Not found, `Deleted` (or, with no series row ever, the date in `DeletedDates`) and the email is handled silently. A date missing while the series' row is there is restored, never marked.

**Target:** the default calendar if pcb may write to it, else the first writable one, else a retry.

- [ ] **Step 1: Write the failing tests** on the fake with a running `Serve` (as `answers_test.go` does):
  - `TestAliasesOffReadsNoMail`: zero calls under `/mail/v4/messages`.
  - `TestAliasEventAppears`: in the default calendar, served over CalDAV after the pass; a second pass opens no message and writes nothing.
  - `TestAliasFirstReadingThirtyDays`: an event over, and an email 31 days old, are not added.
  - `TestAliasReadingOncePerMinute`.
  - `TestAliasWriteRetried`: Sync fails once (500); the next email is applied in the same pass; the first lands after 30 s, once.
  - `TestAliasCrashAfterSyncIsAdopted`: the record's second save fails; after a restart there is one row, and a later update applies.
  - `TestAliasDatesDeletedByProtonComeBack`: `DeleteEvent` on a date after pcb's series write; the next pass restores it with the moved time.
  - `TestAliasDeletedStaysDeleted`; `TestAliasMovedToOtherCalendarFollowed`; `TestAliasDeletedDateThenSeriesInvited` (the series is added).
  - `TestAliasTwentyAnHour`: 25 invitations give 20 events, and 25 an hour later.
  - `TestAliasRecordsPurged`: gone 30 days after `Ends`; kept for an endless series.
  - `TestAliasMailFailureKeepsPass`: `DenyMail` leaves the sync pass successful and sets `AliasMailFailingSince`; a success clears it.
  - `TestAliasLogsNoPersonalData`: the log of an added, an ignored and a failed email holds neither title, address nor UID.
- [ ] **Step 2: Run** `go test ./internal/service/ -run TestAlias`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run again with `-race`.** Expected: PASS.
- [ ] **Step 5: Commit** `✨ Keep alias invitations up to date after each sync`.

### Task 5: The switch and the alert

**Files:**
- Modify: `internal/service/hub.go` (`SetAliases`, `AccountInfo.Aliases`), `internal/ctl/{server,client,wire,alerts}.go`, `internal/cli/account.go`, and their tests

**Interfaces — produces:**
- `(h *Hub) SetAliases(ctx, selector string, on bool) (AccountInfo, error)`; on, the same mail check as `SetAnswers`.
- `POST /v2/accounts/{id}/aliases` with `AliasesRequest{On bool}` (`on`); `(*ctl.Client).SetAliases(ctx, accountID string, on bool) (service.AccountInfo, error)`.
- `pcb account aliases on|off`, `Hidden: true`; `aliases` in `pcb account list --json`.
- `CodeAliasMailUnread = "alias-mail-unread"`, a warning from one hour of failures: `pcb could not read the invitations sent to your aliases for an hour: their events may be out of date`; fix `run pcb login; if it stays, run pcb account aliases off`.

- [ ] **Step 1: Write the failing tests**
  - `TestSetAliasesNeedsMail`: with `DenyMail`, exit 10 and `state.json` unchanged.
  - `TestSetAliasesOffStopsReading`: records kept; on again, an update that arrived meanwhile applies.
  - `TestAliasesRoute` and `TestAccountAliasesCommand`: through the daemon and without it, the same JSON.
  - `TestAccountAliasesHidden`: absent from `pcb account --help`.
  - `TestAliasMailAlert`: none at 59 min, a warning at 60, gone after a success, none with the switch off.
- [ ] **Step 2: Run** `go test ./internal/service/ ./internal/ctl/ ./internal/cli/ -run Alias`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run again**, then the gate. Expected: PASS.
- [ ] **Step 5: Commit** `✨ Add the aliases switch`. Open PR 2.

---

## PR 3 — Answer as the alias (phase 3)

### Task 6: The alias is the person, for its event only

**Files:**
- Modify: `internal/service/aliases.go`, `agenda.go`, `write.go`, `answers.go` (every caller of `ownAddresses`), and their tests

**Interfaces — produces:**
- `(l *Local) aliasFor(uid string) (store.AliasEvent, bool)`: from a copy of the records in memory, loaded on first use and replaced at each update.
- `(l *Local) ownFor(uid string) func(string) bool`: `ownAddresses` plus that event's alias. Callers that handle one event use it; `occurrences` builds one per UID.
- `Addresses` adds the aliases of the records that are not `Deleted`, while the switch is on.

- [ ] **Step 1: Write the failing tests**
  - `TestAliasInvitationInAgenda`: `invitations_list` shows it with the alias's answer; declined, it is free in free/busy.
  - `TestAliasOwnForItsEventOnly`: another event that invites the same alias, without a record, is not the person's.
  - `TestAliasInAddressSet`: in `calendar-user-address-set` with the switch on, absent with it off.
- [ ] **Step 2: Run** `go test ./internal/service/ ./internal/caldav/ ./internal/mcp/ -run Alias`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run again.** Expected: PASS.
- [ ] **Step 5: Commit** `✨ Recognise the alias on its invitations`.

### Task 7: The answer's route and its record

**Files:**
- Create: `internal/service/aliasanswer.go`, `aliasanswer_test.go`
- Modify: `internal/service/answers.go`, `answerplan.go`, `answerloop.go`, `agenda.go` (`respondPlan`), `internal/store/answers.go`, `internal/mcp/{errors,tools_write}.go`

**Interfaces — produces:**
- `AnswerWrite` and `store.AnswerIntent` gain `MailFrom, MailTo string`: the mailbox's address and the reverse alias; both empty for a direct invitation, so an intent written before reads unchanged.
- `(l *Local) routeAnswer(uid string, a *AnswerWrite) error`: fills them from the record, with `MailFrom` the email of `MailboxID`. Refuses `RefuseAliasesOff = "pcb:aliases-off"` and `RefuseAliasNoReply = "pcb:alias-no-reply"` (no reverse alias, or one equal to the organizer's or the sender's address), both 403, texts `this alias's invitations are no longer kept up to date: turn them on again to answer` and `this invitation can only be answered from its email`.
- `leaksAccount(m mail.Message, addrs []gpa.Address) bool`.
- `aliasStatusOps(g Group, writes []rowStatus, d Defaults) ([]events.Op, error)`: each row re-sent as stored, with only those attendees' statuses changed, in one `Sync`.

**Rules:**
- `sendReply` takes the sender's key and address from `MailFrom`, the recipient from `MailTo`; `BuildReply` keeps `From` = the alias and `To` = the organizer. `standing`'s keyless check is on `MailFrom`.
- `recordAnswer` uses `aliasStatusOps` in place of `PutAttendeeStatus`, and sets the record's `AnsweredAt`. It is repeatable, as today.
- `standing` also drops the answer (`dropChanged`) when an alias event's `SharedSignedDigest` differs from the intent's `Meeting`, the `SEQUENCE` being equal.
- A refusal by `leaksAccount` is `RefuseReplyNotSent`: nothing left, nothing recorded.

- [ ] **Step 1: Write the failing tests**
  - `TestAliasAnswerFromCalendarApp` and `TestAliasAnswerFromAgent`: one email in `SentMail`, from the mailbox to the reverse alias; its ICS has exactly one `ATTENDEE`, the alias, and the organizer's `ORGANIZER`; the row shows the answer; no `PUT …/attendees` call.
  - `TestAliasAnswerNeverWritesOrganizer`: no `To` equals the organizer's address, across the three answers.
  - `TestAliasAnswerLeakRefused`: the account's address in the event's title gives `pcb:reply-not-sent` and no email.
  - `TestAliasAnswerRefusals`: aliases off; no `Reply-To`; `Reply-To` equal to the organizer; answers off (as a direct invitation).
  - `TestAliasAnswerResetsDates`: a series answer resets its dates' statuses and keeps their content.
  - `TestAliasAnswerMovedWithoutSequence`: the event moves while the status write is retried; the answer is dropped with its activity.
  - `TestAliasAnswerFinishesAfterSwitchOff`.
  - The restart tests of `answers_test.go` (stops at `drafted`, `sending`, `sent`) also run on an alias event, through one shared table.
- [ ] **Step 2: Run** `go test ./internal/service/ ./internal/mcp/ -run 'AliasAnswer|Answer'`. Expected: the new ones FAIL, the others PASS.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run again with `-race`**, then the gate. Expected: PASS.
- [ ] **Step 5: Commit** `✨ Answer invitations as the alias`. Open PR 3.

---

## PR 4 — Show it, document it, check it live (phase 4)

### Task 8: pcb-ui, docs and the decision

**Files:**
- Modify: `internal/ui/model.go`, `internal/ui/desktop/account.go`, `internal/ui/notify.go` and their tests; `internal/cli/account.go` (no longer hidden); `docs/{security,commands,desktop,thunderbird,agents,troubleshooting}.md`; `spec/decisions/0025-invitations.md` (*Not done*), `spec/designs/2026-12-09-invitations-design.md` §4 (a pointer)
- Create: `spec/decisions/0027-alias-invitations.md` and its line in `INDEX.md`

- [ ] **Step 1: Write the failing tests**: `TestAliasesToggle` (label `Add invitations sent to my SimpleLogin aliases`, sub-line as design §7, calls `SetAliases`, reverts on a refusal), `TestAliasesToggleSignedOut` (disabled when off), `TestAccountAliasesListed` (in the help).
- [ ] **Step 2: Run** `go test ./internal/ui/... ./internal/cli/ -run Aliases`. Expected: FAIL.
- [ ] **Step 3: Implement**, then `make screenshots`.
- [ ] **Step 4: Write the docs.** `security.md` says which emails are opened, that bodies are not decrypted, and the accepted limit: a forged change from a domain without DMARC cannot be told from a real one. `thunderbird.md` says Proton's web app shows no answer buttons on these events.
- [ ] **Step 5: Run the gate.** Expected: PASS. Commit `✨ Show the aliases switch in pcb-ui`. Open PR 4 as a draft.

### Task 9: Live check (controller and author; one approved login)

On the test account, with the real `pcb serve`, the kept alias, Google and Thunderbird:
- [ ] Switch on: an earlier invitation and a new one appear.
- [ ] In Google: rename, move, change one date, cancel one date, cancel all. Each reaches Thunderbird.
- [ ] Answer from Thunderbird, then through MCP: Google shows the alias's answer, and the received email shows the alias only.
- [ ] A Proton organizer (the second test account) invites the alias, sees its answer, then moves and cancels the event.
- [ ] A forged sender, if one can be staged from a domain of the author's: note what SimpleLogin and pcb do.
- [ ] The author looks at a cancelled alias event in Proton's web app.
- [ ] Record it in `spec/experiments/E22-alias-invitations-live.md` without addresses or IDs, clean up, mark PR 4 ready, close https://github.com/Barben360/proton-calendar-bridge/issues/153 on merge.
