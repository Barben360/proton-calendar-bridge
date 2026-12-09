# Invitations phase 2 (answering invitations) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The person answers an invitation (accept, maybe, decline) from a calendar app or through an agent: pcb emails the REPLY to the organizer exactly once and records the answer in Proton, behind a per-account **answers** switch that is off by default.

**Architecture:** A new package `internal/proton/mail` builds the REPLY (plain text plus `invite.ics`) and sends it through drafts, then send, on pcb's own `api.Client` (go-proton-api types and package builders, never its retrying HTTP client). Each answer becomes an intent record in a sealed per-account file (`answers.sealed`) before any call, and advances step by step: upgrade, draft, sending, sent, recorded. An engine in `internal/service` runs the steps in the foreground for a CalDAV PUT or an MCP call, then resumes or retries them in the background with the design's backoff. The CalDAV planner turns a PARTSTAT change on an invitation into that answer while the switch is on. The switch, its activity log and its alerts reach ctl, the CLI, pcb-ui and MCP the way the CalDAV and MCP switches already do.

**Tech Stack:** Go; go-proton-api types (`CreateDraftReq`, `SendDraftReq.AddTextPackage`/`AddMIMEPackage`, `SendPreferences`, `PublicKey`, `Message`, labels and flags); gopenpgp; pcb's `internal/proton/api` client; the fake Proton `internal/proton/protontest` (its go-proton-api backend already serves drafts, attachments, send, keys and mail settings); Fyne for pcb-ui; the MCP go-sdk.

**Spec:** `spec/designs/2026-12-09-invitations-design.md` (§2 phase 2, §3, §6.2 to §6.5, §6.7, §7, §9 issues 2a to 2f, §10, §11). Read with `spec/experiments/E20-invitations-live.md` (current conclusion). §6.6 and issue https://github.com/Barben360/proton-calendar-bridge/issues/123 are not built: Proton applies attendees' replies by itself (E20 15.5), and the issue is closed.

## Global Constraints

- The **answers** switch is per account, stored in `state.json`, **off by default**. CLI `pcb account answers on|off`, ctl `/v2/accounts/{id}/answers`, pcb-ui row "Answer invitations from my calendar apps".
- Turning it on needs Proton to allow mail. Gate it on one cheap mail call (`GET /mail/v4/settings`), never on the login-time scope list (https://github.com/Barben360/proton-calendar-bridge/issues/133). Without mail it fails with exit 10, "Proton does not let pcb send email for this account", and the switch stays off.
- While the switch is on: `OPTIONS` on the account's URLs advertises `calendar-auto-schedule`, and every ATTENDEE of an event the account organises is served with `SCHEDULE-AGENT=CLIENT` (render time, never stored). While it is off, the account's own PARTSTAT edits are ignored as today.
- Refusals and failures:
  - 403 `pcb:invitation` (any change but the account's PARTSTAT and the alarms);
  - 403 `pcb:invitation-occurrence` (an answer to one occurrence);
  - 502 `pcb:reply-not-sent` (nothing recorded);
  - 504 `pcb:reply-outcome-unknown` (nothing written, resolved in the background);
  - 429 with `Retry-After` beyond 20 replies an hour per account;
  - 204 when the email left but the status write failed (retried in the background).
- Effect order (design §6.3): `upgrade` (auto-added row only), REPLY email, attendees PUT (`Status`, `UpdateTime` = now), the exception rows' status reset, read back and patch the cache.
- Exactly once: an intent record in the account's sealed store before any call (UID, recurrence, PARTSTAT, the draft's ID once created, the step reached). A restart resumes from the step reached and never re-sends an email marked sent. A reply is never re-sent automatically. Not sent: the draft is deleted and an activity entry `reply not sent` is written.
- Retries of the status write and of the resolution: backoff **30 s, 2 min, 10 min, then every hour**.
- Alerts, computed from the intent records, clear by themselves:
  - `answer-not-recorded`: a warning, an error after 24 h;
  - `answer-outcome-unknown`: an error;
  - `mail-scope-missing`: an error while the switch is on and Proton stops allowing mail.

  They end when the write or the resolution succeeds, a newer answer settles, the event ends, the row disappears, or the switch is turned off. Turning the switch off drops the pending records, each with an activity entry.
- Activity log: the last **100** entries in the sealed store; pcb-ui shows the last **10**, newest first. A successful reply sends no desktop notification.
- MCP: `invitations_list` (needs `read`), `invitation_respond` (needs the new capability `respond`). Form elicitation confirms; a client that cannot ask is refused unless the token has `unconfirmed-respond`, which implies `respond`. The `full` profile includes `respond`, not `unconfirmed-respond`. Tokens created before keep working without `respond`.
- Deleting an invitation stays refused (`pcb:invitation`). pcb gets no button or command that acts on an event (author). No address book read; the mailbox is never changed except pcb's own drafts.
- Repository rules:
  - Never copy from ProtonMail/WebClients or proton-bridge (GPL). go-proton-api (MIT) is used as a library and credited.
  - Tests bite, against the fake Proton, never the network.
  - `--json` envelope and exit codes unchanged; new JSON fields are additive.
  - No secret, address, Proton ID or message ID of the author or the counterparties in the repository, logs or recordings.
  - Live calls only against the test account: one login per lab run, 60 s apart, `Retry-After` honoured.
  - Gitmoji commit subjects and pull request titles, squash merge.
  - Docs and `make screenshots` in the same pull request as the behaviour (design §11). Workflow files pushed over SSH.
- Gate before each pull request: `make lint test` and `GOOS=windows go vet ./...`.

## Review Focus

1. **A send that times out but completes on Proton's side.** The client gets 504. The background resolution then reads the draft as sent: the status is written, no second email goes out, and an equal re-PUT answers 204 with no email. Test: Task 9 `TestAnswerTimedOutSendCompletesLater`.
2. **Thunderbird re-PUTs the same answer** (offline retry, or the echo after success). A PARTSTAT equal to the row's status plans no answer: 204, no call. Test: Task 7 `TestAnswerEqualToStoredIsNoop`.
3. **The organizer updates the event while a status write is being retried.** Proton reset the answer to needs-action and SEQUENCE went up, so the retry is dropped with an activity entry and never writes the old answer onto the new version. Test: Task 9 `TestRetryDroppedWhenOrganizerUpdates`.
4. **An invitation sent to a secondary address (alias) of the account.** The REPLY goes from that address, with that address's draft `AddressID`, not from the primary. Test: Task 8 `TestReplyFromInvitedAlias`.
5. **An external organizer's row lists the organizer as an attendee** (E20 15.1: statuses [3, 0]). The answer changes the account's attendee only, never the organizer's. Test: Task 7 `TestAnswerPicksOwnAttendeeNotOrganizer`.

---

## Before this plan

- `feat/invitations` holds phases 0 and 1 (https://github.com/Barben360/proton-calendar-bridge/pull/128).
- Findings F1 (https://github.com/Barben360/proton-calendar-bridge/issues/132) and F3 (https://github.com/Barben360/proton-calendar-bridge/issues/134) stay their own issues.
  - Task 8 re-pins the key packets after pcb's **own** upgrade.
  - A Proton invitation first answered in the web app hits F3: 403 `pcb:untrusted-key` until #134 is fixed.

## Pull request A (issue https://github.com/Barben360/proton-calendar-bridge/issues/119): send email through Proton, exactly once — Tasks 1 to 4

### Task 1: The calls of an answer and the REPLY message

**Files:**
- Create: `internal/proton/events/answer.go`, `internal/proton/events/answer_test.go`, `internal/proton/cards/rewrap.go`, `internal/proton/cards/rewrap_test.go`, `internal/proton/mail/reply.go`, `internal/proton/mail/reply_test.go`, `internal/proton/protontest/answer.go`
- Modify: `internal/proton/protontest/events.go` (route `upgrade` and `attendees/{id}` in `serveEvents`)

**Interfaces:**
- Produces:
  - `events.Upgrade(ctx, c *api.Client, calID, eventID, sharedKeyPacket string) error`: `PutOnce` of `{"SharedKeyPacket": …}` on `/calendar/v1/{cal}/events/{id}/upgrade`. Its errors are `PutPersonal`'s (`ErrAmbiguous`, `*api.Error`, `api.ErrNotSent`).
  - `events.PutAttendeeStatus(ctx, c, calID, eventID, attendeeID string, status int, updateTime int64) error`: `PutOnce` of `{"Status": s, "UpdateTime": t}` on `/calendar/v1/{cal}/events/{id}/attendees/{attendeeID}`. No `Comment` (see Task 13).
  - `events.StatusNeedsAction, StatusTentative, StatusDeclined, StatusAccepted` = 0, 1, 2, 3.
  - `cards.Rewrap(addressKeyPacket string, addr, calendar *crypto.KeyRing) (string, error)`: decrypts the session key with `addr`, encrypts it to `calendar`'s primary key, base64.
  - `mail.Answer` (`AnswerAccepted = "accepted"`, `AnswerTentative = "tentative"`, `AnswerDeclined = "declined"`) with `PartStat() string` and `Status() int`.
  - `mail.Reply{From, To string; ProtonOrganizer bool; Answer Answer; Comment string; Event ical.Component; Now time.Time}`.
  - `mail.BuildReply(r Reply) (Message, error)`, where `Message{Subject, Body string; ICS []byte}`.
  - Fake:
    - `(*Fake).UpgradeCalls() []UpgradeCall`: one per request, `{CalendarID, EventID, Body}`.
    - `(*Fake).AttendeeCalls() []AttendeeCall`: one per request, `{CalendarID, EventID, AttendeeID string; Status int; UpdateTime int64}`.
    - Upgrade swaps `AddressKeyPacket`/`AddressID` for `SharedKeyPacket` once the packet opens with the calendar key, else 422/2001.
    - The attendees PUT sets the row's status, refuses an `UpdateTime` older than the stored one (422/2001) and answers 422/2501 for an unknown ID.
    - Both move `ModifyTime` and record a feed update.
- REPLY rules:
  - ICS: `METHOD:REPLY`, `PRODID:-//pcb//proton-calendar-bridge//EN`, `VERSION:2.0`, `CALSCALE:GREGORIAN`, then one VEVENT copied from `Event`: UID, DTSTART, DTEND, SEQUENCE, RECURRENCE-ID, ORGANIZER, RRULE, EXDATE, LOCATION and SUMMARY as stored (TZID kept, no VTIMEZONE, as pcb serves them, E08). Then `DTSTAMP` = Now in UTC, `COMMENT` when set, `X-PM-PROTON-REPLY:true` when `ProtonOrganizer`, and exactly one `ATTENDEE;PARTSTAT=<p>:mailto:<From>`.
  - Subject: `Accepted: <SUMMARY>`, `Tentatively accepted: <SUMMARY>` or `Declined: <SUMMARY>`.
  - Body: `<From> has accepted: <SUMMARY>, <start>`, with "has tentatively accepted" or "has declined" for the other answers. `<start>` is formatted `Mon 9 Dec 2026 09:00 (Europe/Paris)`, an all-day event as `Mon 9 Dec 2026`. A comment follows on its own line, after a blank line.

- [ ] **Step 1: Write the failing tests.**
  - `TestUpgradeBody`, on the fake, against a row with `AddressKeyPacket: true`:
    - the call logged has exactly the body key `SharedKeyPacket`;
    - the row then serves `SharedKeyPacket` and neither `AddressKeyPacket` nor `AddressID`.
  - `TestPutAttendeeStatus`: the fake's attendee status becomes 3. A second call with an older `UpdateTime` returns an `*api.Error` with code 2001.
  - `TestRewrapOpensWithCalendarKey`: the rewrapped packet decrypts with the calendar keyring to the same session key bytes.
  - In `reply_test.go`:
    - `TestReplyICSHasOneAttendeeWithPartstat`: parse the ICS. Assert `METHOD:REPLY`, exactly one ATTENDEE whose only parameter is `PARTSTAT=ACCEPTED`, ORGANIZER and UID equal to the event's, and `DTSTAMP` equal to Now.
    - `TestReplyProtonOrganizerFlag`: `X-PM-PROTON-REPLY:true` is present only when `ProtonOrganizer`.
    - `TestReplyCopy`: the exact Subject and Body for each answer, a timed and an all-day start, with and without a comment.
- [ ] **Step 2: Run them.** Run `go test ./internal/proton/events/ ./internal/proton/cards/ ./internal/proton/mail/ -run 'Upgrade|AttendeeStatus|Rewrap|Reply'`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** the functions and fake routes as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Add the Proton calls and the REPLY message of an answer`.

### Task 2: Mail calls, the fake's mail, and the RSVP probe

**Files:**
- Create: `internal/proton/mail/calls.go`, `internal/proton/mail/calls_test.go`, `internal/proton/protontest/mail.go`, `internal/lab/probe/rsvp.go`, `internal/lab/probe/rsvp_test.go`, `spec/experiments/E21-answer-transport-live.md`
- Modify: `internal/proton/api/client.go` (+ `client_test.go`), `cmd/pcb-lab/invitations.go`, `cmd/pcb-lab/probe.go`, `cmd/pcb-lab/main_test.go`

**Interfaces:**
- Consumes: Task 1's `events.Upgrade`, `events.PutAttendeeStatus`, `cards.Rewrap`, `mail.BuildReply`.
- Produces:
  - `api.(*Client).PostOnce(ctx, path string, body, out any) error`: `PutOnce`'s policy for a POST.
  - `api.(*Client).PostMultipartOnce(ctx, path string, fields map[string]string, files []api.FilePart, out any) error`, with `FilePart{Field, Name, ContentType string; Data []byte}`.
  - `mail.MailAvailable(ctx, c) (bool, error)`: `GET /mail/v4/settings`. 200 is true; 403 with code 9101 is `false, nil`; anything else is an error.
  - `mail.Recipient{Scheme gpa.EncryptionScheme; Key *crypto.KeyRing; Internal bool}`, and `mail.LookupRecipient(ctx, c, email string) (Recipient, error)` (`GET /core/v4/keys?Email=`):
    - an internal recipient type is `InternalScheme`;
    - an external address with a key is `PGPMIMEScheme`;
    - any other is `ClearScheme`.
  - `mail.Draft{ID string; attKey *crypto.SessionKey}` and `mail.CreateDraft(ctx, c, from gpa.Address, kr *crypto.KeyRing, to string, m Message) (Draft, error)`:
    - `POST /mail/v4/messages`, the body encrypted to `kr`, `text/plain`, no ParentID (design §6.4);
    - then `POST /mail/v4/attachments` with `invite.ics`, type `text/calendar; method=REPLY; charset=utf-8`, signed and encrypted as go-proton-api's `UploadAttachment` does.
  - `mail.LoadDraft(ctx, c, kr, draftID string) (Draft, State, error)`: reads the draft back, its attachment key included, after a restart.
  - `mail.SendDraft(ctx, c, d Draft, kr, to string, r Recipient, m Message) error`:
    - `AddTextPackage` for Internal and Clear;
    - `AddMIMEPackage` (body and ICS as one MIME) for PGP/MIME;
    - one `PostOnce`. Errors: `api.ErrNotSent`, `*api.Error`, or `mail.ErrAmbiguous`.
  - `mail.SendDirect(ctx, c, from gpa.Address, kr, to string, r Recipient, m Message) error`: `POST /mail/v4/messages/send/direct` in the research's shape (`{Message, AttachmentKeys, AutoSaveContacts: 0, Packages}`).
  - `mail.State` (`StateDraft`, `StateSent`, `StateGone`) and `mail.DraftState(ctx, c, draftID string) (State, error)`. It reads `GET /mail/v4/messages/{id}`:
    - `MessageFlagSent` or label `SentLabel`/`AllSentLabel` is `StateSent`;
    - 422/2501 or 404 is `StateGone`;
    - else `StateDraft`.
  - `mail.DeleteDraft(ctx, c, draftID string) error`: `PUT /mail/v4/messages/delete {"IDs":[id]}`.
  - Fake:
    - `(*Fake).SentMail() []SentMail`, with `SentMail{DraftID string; Direct bool; From string; To []string; Schemes map[string]int; Subject, Body, ICS string}`. Each is decrypted with the sender's keys, so a test sees what would leave.
    - `(*Fake).DenyMail(on bool)`: every `/mail/` route answers 403/9101.
    - `(*Fake).SetRecipientKey(email string, key *crypto.Key)`.
    - A `send/direct` route that records and answers `{Sent: …}`.
  - `probe.RSVP(ctx, s, rec, o RSVPOptions) (RSVPResult, error)`:
    - `RSVPOptions{CalendarID, EventID string; Answer mail.Answer; Transport string ("drafts"|"direct"); Username string; Password []byte}`;
    - `RSVPResult{Upgrade Answer "upgrade"` (`Skipped` when the row has no `AddressKeyPacket`)`; Reply Answer "reply"; DraftStateAfter string "draft_state_after"` (drafts only)`; Attendee Answer "attendee_put"; RowAfter RowFacts "row_after"}`.
    - Order: upgrade, REPLY, attendees PUT. The keys are unlocked as `writematrix` does (`PCB_LAB_USERNAME`, `PCB_LAB_PASSWORD`; scope elevation, no login).
  - Command `pcb-lab probe invitation-rsvp --calendar ID --event ID --answer accepted|tentative|declined --transport drafts|direct --yes`: refused without `--yes` (it writes and sends email). It needs `--state-dir` and takes `--record-dir`.

- [ ] **Step 1: Write the failing tests.**
  - `TestPostOnceNeverRetries`: the fake answers 502, then 200. One call, one request, the error returned.
  - `TestPostMultipartOnceFields`: the fake receives the fields and files as sent.
  - `TestMailAvailable`: 200 gives true; with `DenyMail(true)`, false and no error; 500 gives an error.
  - `TestLookupRecipientSchemes`: a fake user's address is Internal, a `SetRecipientKey` address PGP/MIME, any other Clear.
  - `TestDraftThenSendDeliversReply`, for each scheme:
    - `SentMail()` has one entry whose `ICS` holds `METHOD:REPLY` and whose `To` is the organizer;
    - `DraftState` then reads `StateSent`.
  - `TestDraftStateDraftAndGone`, and `TestDeleteDraftOnlyOwnDraft` (the IDs sent are exactly the draft's).
  - `TestSendDirectRecorded`: `SentMail()[0].Direct` is true.
  - `TestRSVPProbeOrder`, in `rsvp_test.go` against `labtest`:
    - the front logged `upgrade`, then the mail calls, then the attendees PUT;
    - without `AddressKeyPacket` the upgrade is `Skipped`;
    - no recorded file holds the organizer address or the subject.
  - In `main_test.go`: `invitation-rsvp` without `--yes` exits 2 and sends no request.
- [ ] **Step 2: Run them.** Run `go test ./internal/proton/api/ ./internal/proton/mail/ ./internal/lab/probe/ ./cmd/pcb-lab/ -run 'PostOnce|Multipart|MailAvailable|Recipient|Draft|SendDirect|RSVP|invitation-rsvp'`. Expected: FAIL.
- [ ] **Step 3: Implement** the calls, the fake's mail and the probe as specified. The fake taps `POST /mail/v4/messages/{id}` and proxies it to the go-proton-api backend, which marks the message sent.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `🧪 Add the mail calls and the pcb-lab RSVP probe`.
- [ ] **Step 6 (controller, live; no new login: the existing `pcb-lab` session is resumed).** On the test account:
  - The external organizer (Gmail, through the Google Calendar connector) sends two invitations.
  - Run `invitation-rsvp --transport drafts` on the first and `--transport direct` on the second.
  - Read through the Gmail connector: whether each REPLY arrived and renders as an answer, and whether Google Calendar shows the test account's status.
  - A Proton organizer's invitation needs the author to send it; then run the probe on its auto-added row, so that the upgrade is exercised.

  Record in `E21-answer-transport-live.md` (E03's shape): each answer, `draft_state_after`, and whether `send/direct` serves a third-party client. No address and no ID. Commit `🧪 Record the answer transport live check (E21)`.

### Task 3: The sealed answer store

**Files:**
- Create: `internal/store/answers.go`, `internal/store/answers_test.go`
- Modify:
  - `internal/service/local.go`: `Logout` wipes it;
  - `internal/service/hub.go:510`: `Remove`'s file list gets `answers.sealed`;
  - `internal/doctor/list.go`: a `FileModeCheck` 0600 for `answers.sealed`.

**Interfaces:**
- Produces:
  - `store.AnswerStep`: `StepPrepared` (`"prepared"`), `StepUpgraded`, `StepDrafted`, `StepSending`, `StepSent`.
  - `store.AnswerIntent`:
    ```go
    type AnswerIntent struct {
        ID, CalendarID, EventID, UID string
        RecurrenceID    *int64 // nil in phase 2: series answers only
        Answer          string // accepted | tentative | declined
        Comment         string
        NoReply         bool // SCHEDULE-AGENT=CLIENT: record only, no email
        Sequence        int  // the organizer's SEQUENCE when answered
        Previous        int  // the account's status before the answer
        From, To, Title string
        ProtonOrganizer bool
        DraftID         string
        Step            AnswerStep
        Created, SentAt time.Time
        Attempts        int
        NextTry, Ends   time.Time // Ends zero: no end
        Alarms          json.RawMessage // the Personal writes still to send
    }
    ```
  - `store.ActivityEntry{At time.Time; Kind ActivityKind; Title, Counterparty, Detail string}`. The `ActivityKind` values are `reply-sent`, `reply-not-sent`, `reply-outcome-unknown`, `status-pending`, `status-recorded` and `answer-dropped`.
  - `store.AnswerLog{Intents []AnswerIntent; Activity []ActivityEntry}`, with `store.MaxActivity = 100`.
  - `store.NewAnswers(stateDir string, s seal.Sealer) *Answers`, plus:
    - `Load() (AnswerLog, error)`: a missing file is empty;
    - `Update(ctx, fn func(*AnswerLog) error) error`: under `answers.lock`; it keeps the newest 100 activity entries; an empty log removes the file;
    - `Wipe(ctx) error`.
  - Envelope as `secrets.sealed`'s, AAD `pcb-answers/v1/<sealer>`, no generation mirror: a restored copy can only hold older intents, which the resolution reads again from Proton.

- [ ] **Step 1: Write the failing tests.**
  - `TestAnswersRoundTripSealed`: the file never contains the title or the counterparty in clear; `Load` returns what `Update` wrote.
  - `TestAnswersKeepsNewest100`: 130 entries in, the 100 newest kept, in order.
  - `TestAnswersWrongKeyFails`: `seal.ErrCorrupt` or `ErrNoKey`, never an empty log.
  - `TestAnswersEmptyRemovesFile`.
  - In `internal/service`: `TestLogoutWipesAnswers` (the file is gone after `pcb logout`).
- [ ] **Step 2: Run them.** Run `go test ./internal/store/ ./internal/service/ -run 'Answers'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified, reusing the envelope code of `secrets.go` without its mirror.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Keep answers and their activity in a sealed store`.

### Task 4: Send a REPLY exactly once

**Files:**
- Create: `internal/proton/mail/send.go`, `internal/proton/mail/send_test.go`

**Interfaces:**
- Consumes: Task 2's calls.
- Produces:
  - `mail.Transport` (`TransportDrafts`, `TransportDirect`), with `mail.DefaultTransport = TransportDrafts`. This is design §6.4's default. E21 (Task 2, step 6) switches it only if drafts fail for a third-party client; that would be a one-line change plus a note in E21 and the design.
  - `mail.Journal`, the caller's durable record, written before the next call:
    - `Drafted(ctx, draftID string) error`;
    - `Sending(ctx) error`.
  - `mail.Outcome` (`OutcomeSent`, `OutcomeNotSent`, `OutcomeUnknown`) and `mail.Result{Outcome Outcome; DraftID string; Cause error}`.
  - `mail.Send(ctx, c, from gpa.Address, kr, to string, r Recipient, m Message, draftID string, j Journal) Result`:
    - With `draftID == ""` it creates the draft, then calls `j.Drafted`; a journal failure deletes the draft and returns `NotSent`.
    - With a `draftID` it first reads `DraftState`: Sent returns Sent, Gone returns NotSent.
    - It then calls `j.Sending`, then `SendDraft` once:
      - nil is `Sent`;
      - `api.ErrNotSent`, or a 4xx that is not session-wide, deletes the draft and returns `NotSent`;
      - anything else is `Resolve`d at once.
  - `mail.Resolve(ctx, c, draftID string) Result`:
    - `StateSent` is `Sent`;
    - `StateDraft` is `DeleteDraft`, then `NotSent` (`Unknown` if the delete fails);
    - `StateGone` is `NotSent`;
    - a read error is `Unknown`.
  - Never a second `SendDraft` for one draft ID within a call.

- [ ] **Step 1: Write the failing tests** (fake plus an in-memory journal).
  - `TestSendOnceOn5xx`: the send answers 502, so there is exactly one send request. The draft reads draft and is deleted. `OutcomeNotSent`, and `SentMail()` is empty.
  - `TestSendTimeoutResolvedSent`: `HoldNext` on the send, the caller's context times out, then the hold is released. Resolve sees Sent, so `OutcomeSent` with exactly one mail.
  - `TestSendTimeoutResolveFails`: the send stalls and the message GET answers 503. `OutcomeUnknown`, the draft kept, and the journal shows `Sending`.
  - `TestJournalOrder`: `Drafted` is recorded before the attachment upload's answer is used and `Sending` before the send request. Assert by the journal's timestamps against the fake's call log.
  - `TestSendExistingDraftAlreadySent`: a draft ID that reads sent gives `OutcomeSent` and no send request.
- [ ] **Step 2: Run them.** Run `go test ./internal/proton/mail/ -run 'Send|Journal|Resolve'`. Expected: FAIL.
- [ ] **Step 3: Implement** `Send` and `Resolve` as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Send a reply through Proton exactly once`. Open pull request A into `feat/invitations` with Tasks 1 to 4 (and E21 once Task 2's live step ran).

## Pull request B (issue https://github.com/Barben360/proton-calendar-bridge/issues/120): answer invitations from CalDAV clients — Tasks 5 to 9

### Task 5: The answers switch

**Files:**
- Modify:
  - `internal/store/state.go`: `Answers bool \`json:"answers,omitempty"\`` (off is absent: an older pcb still reads a state.json with the switch off);
  - `internal/service/api.go`: `AccountInfo.Answers bool \`json:"answers"\``;
  - `internal/service/hub.go`: `SetAnswers`;
  - `internal/service/health.go`: `Health.MailAvailable *bool \`json:"mail_available,omitempty"\``, `Health.AnswersOn bool \`json:"answers_on,omitempty"\``;
  - `internal/service/serve.go` and `objects.go` (`refreshSettings`, `loadKeys`: read `MailAvailable` with `AutoImportInvite`);
  - `internal/ctl/server.go`, `wire.go`, `client.go`.
- Test: `internal/service/hub_test.go`, `internal/ctl/server_test.go`, `internal/store/state_test.go`

**Interfaces:**
- Consumes: `mail.MailAvailable` (Task 2).
- Produces:
  - `(*Local).MailAvailable(ctx) (bool, error)`, through `withSession`.
  - `(*Hub).SetAnswers(ctx, selector string, on bool) (AccountInfo, error)`, via `setSwitch`:
    - turning on needs the account signed in, else a MustAct with hint "run pcb login";
    - `MailAvailable` false is a MustAct (exit 10) with the exact message "Proton does not let pcb send email for this account" and hint "answering invitations stays off", and nothing is written;
    - an error is Blocked (exit 20) and nothing is written;
    - turning off writes at once (Task 9 adds the drop of pending answers).
  - ctl `POST /v2/accounts/{id}/answers` with `AnswersRequest{On bool \`json:"on"\`}`, and `ctl.(*Client).SetAnswers(ctx, accountID string, on bool) (service.AccountInfo, error)`. The design wrote `PUT`; the existing switch routes are POST, and design §10 leaves ctl names to the builder.

- [ ] **Step 1: Write the failing tests.**
  - `TestSetAnswersOnNeedsMail`: with `DenyMail(true)`, exit code 10, the exact message, and `state.json` without `answers`.
  - `TestSetAnswersOnAndOff`: `AccountInfo.Answers` true, then false, and `state.json` follows.
  - `TestSetAnswersSignedOutRefused`.
  - `TestStateAnswersOmittedWhenOff`: the marshalled state has no `answers` key.
  - `TestHealthMailAvailable`: after a pass with mail allowed, true. With `DenyMail(true)` and the clock past `settingsRefresh`, false.
  - `TestCtlSetAnswers`: the route round-trips and an unknown account is 404.
- [ ] **Step 2: Run them.** Run `go test ./internal/store/ ./internal/service/ ./internal/ctl/ -run 'Answers|MailAvailable'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Add the answers switch, gated on Proton allowing mail`.

### Task 6: What CalDAV advertises and serves while the switch is on

**Files:**
- Modify:
  - `internal/service/hub_route.go`: `Router` gets `AnswersOn(localID string) bool`, implemented by `Hub` and the test doubles;
  - `internal/caldav/server.go`: `ServeHTTP` OPTIONS;
  - `internal/service/render.go`: the switch is a render input; the attendees of organised events get the parameter;
  - `docs/thunderbird.md`: answering; use the per-account URL; Thunderbird reads the switch at start and every 30 min.
- Test: `internal/caldav/routing_test.go`, `internal/service/render_test.go`

**Interfaces:**
- Consumes: `store.State.Answers` (Task 5).
- Produces:
  - `OPTIONS` on a path under `/dav/<local-id>/` whose account has `AnswersOn` answers `DAV: 1, 3, calendar-access, calendar-auto-schedule`.
  - Every other path (root, compatibility URLs, unknown IDs) answers `1, 3, calendar-access`, still without credentials (M3-R23). The compatibility URLs choose the account by password, which OPTIONS does not carry.
  - The switch state is mixed into `calKeys.settings`. So a toggle changes every object's ETag and the sync-token generation (ruling M3-R11), and clients fetch the events again.
  - While on, an event whose ORGANIZER is one of the account's addresses gets `SCHEDULE-AGENT=CLIENT` on each ATTENDEE at render time; it is never stored.

- [ ] **Step 1: Write the failing tests.**
  - `TestOptionsAutoScheduleOnlyWhenOn`: the account path with the switch on carries `calendar-auto-schedule`. The same path off, a compatibility path, and another account's path do not. All answer 200 without credentials.
  - `TestScheduleAgentClientOnOrganisedEvents`: on, an organised event's ATTENDEE lines carry `SCHEDULE-AGENT=CLIENT`, while an invitation's and a personal event's do not. Off, none.
  - `TestAnswersToggleChangesETagAndToken`: the ETag and the sync token differ across a toggle, and an old token answers 403 `valid-sync-token`.
  - `TestScheduleAgentEchoIgnored`: a PUT of the organised event with the parameter echoed plans no operation.
- [ ] **Step 2: Run them.** Run `go test ./internal/caldav/ ./internal/service/ -run 'AutoSchedule|ScheduleAgent|AnswersToggle'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Advertise calendar-auto-schedule on accounts that answer invitations`.

### Task 7: Plan an answer

**Files:**
- Modify:
  - `internal/service/writeplan.go`: `Defaults.Answers`, `WritePlan.Answer`, the answer rules in `planner.invitation`, `RefuseInvitationOccurrence`;
  - `internal/service/write.go`: `writeDefaults` passes the switch;
  - `spec/mapping.md` §7 and the invitations paragraph of §8.
- Test: `internal/service/writeplan_test.go`

**Interfaces:**
- Consumes: `store.State.Answers` (Task 5); `mail.Answer` (Task 1).
- Produces:
  - `Defaults.Answers bool`.
  - `RefuseInvitationOccurrence = "pcb:invitation-occurrence"`.
  - `WritePlan.Answer *AnswerWrite`:
    ```go
    type AnswerWrite struct {
        MasterID, AttendeeID string // the row, and the account's attendee on it
        From, Organizer      string // the invited address of the account; ORGANIZER
        Answer               mail.Answer
        Previous             int  // the row's status for the account
        NoReply              bool // the account's ATTENDEE carries SCHEDULE-AGENT=CLIENT
        Upgrade              bool // the master row carries an AddressKeyPacket
        Exceptions           []AttendeeRef // {EventID, AttendeeID}: exception rows to reset
        Sequence             int
        Title                string
        Event                ical.Component // the stored master, for the REPLY
        Ends                 time.Time      // last occurrence's end; zero for no end
    }
    ```
  - `Personal` keeps the client's alarm changes beside an `Answer`.
- Rules (design §6.3), with the switch on and the event an invitation:
  - The account's ATTENDEE is the line whose address is `Own`. Its row attendee is the one whose `Token` equals that line's `X-PM-TOKEN`.
  - Neither found: `RefuseInvitation`, reason "pcb cannot find the account among this invitation's attendees".
  - The master's PARTSTAT for the account becomes `ACCEPTED`, `TENTATIVE` or `DECLINED` and differs from the row's status: an `Answer`.
  - Equal to the row's status: no `Answer`.
  - Any other value (`NEEDS-ACTION`, `DELEGATED`…) that differs: `RefuseInvitation`, reason "an invitation can only be accepted, declined or answered maybe".
  - An exception's PARTSTAT that differs both from its row's status and from the master's new answer, or a new exception that differs from its occurrence only by PARTSTAT: `RefuseInvitationOccurrence`, reason "answering one occurrence is not supported yet: answer the whole series".
  - With the switch off, PARTSTAT is ignored as today. Any other change stays `RefuseInvitation`. `PlanDelete` is unchanged.

- [ ] **Step 1: Write the failing tests.** One per rule:
  - `TestAnswerPlansAnswer`: an external row shape; the fields asserted.
  - `TestAnswerUpgradeOnlyWithAddressKeyPacket`.
  - `TestAnswerEqualToStoredIsNoop` (Review Focus 2).
  - `TestAnswerPicksOwnAttendeeNotOrganizer` (Review Focus 5): statuses [3, 0]; the AttendeeID is the account's.
  - `TestAnswerOffIgnored`: switch off, empty plan.
  - `TestAnswerNeedsActionRefused`.
  - `TestAnswerOccurrenceRefused`: an existing exception, then a new one; code `pcb:invitation-occurrence`.
  - `TestAnswerSeriesResetsExceptions`: two exception rows are listed in `Exceptions`.
  - `TestAnswerWithSummaryChangeRefused`: `pcb:invitation`, no `Answer`.
  - `TestAnswerNoReplyScheduleAgentClient`.
  - `TestAnswerKeepsClientAlarms`: `Personal` is set beside `Answer`.
  - `TestInvitationDeleteStillRefused` (switch on).
- [ ] **Step 2: Run them.** Run `go test ./internal/service/ -run 'Answer|InvitationDelete'`. Expected: FAIL.
- [ ] **Step 3: Implement** the rules inside `planner.invitation`, reusing `sameButAlarms`. The PARTSTAT is compared before the attendees' parameters are dropped.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`. Update `spec/mapping.md`.
- [ ] **Step 5: Commit.** Message: `✨ Plan an answer to an invitation from a CalDAV PUT`.

### Task 8: Run an answer and tell the client

**Files:**
- Create: `internal/service/answers.go`, `internal/service/answers_test.go`
- Modify:
  - `internal/service/write.go`: `PutObject` routes a plan with `Answer` to `executeAnswer`;
  - `internal/service/writeplan.go`: `WriteRefusal` gets `Status int` (0 is 403) and `RetryAfter time.Duration`; new codes;
  - `internal/caldav/write.go`: `pcbRefusal` uses `Status` and sets `Retry-After`;
  - `docs/thunderbird.md`, `docs/security.md` (pcb sends email; no address book; Proton Mail's "sign" setting not read; the only mailbox change is deleting its own unsent draft), SPEC §9.
- Test: `internal/service/answers_test.go`, `internal/caldav/write_test.go`

**Interfaces:**
- Consumes: Tasks 1 to 4 (`events.*`, `cards.Rewrap`, `mail.*`, `store.Answers`), Task 7's `AnswerWrite`.
- Produces:
  - Codes:
    - `RefuseReplyNotSent = "pcb:reply-not-sent"` (Status 502);
    - `RefuseReplyOutcomeUnknown = "pcb:reply-outcome-unknown"` (504);
    - `RefuseTooManyAnswers = "pcb:too-many-answers"` (429, `RetryAfter` until the oldest of the hour's 20 leaves the window).
  - `(*Local) executeAnswer(ctx, w *write, uid string, p planned) error`: `answer` with the plan's `Answer`, `Personal` and no comment.
  - `(*Local) answer(ctx, w *write, a AnswerWrite, personal []PersonalWrite, comment string) error`, the one engine Task 13 reuses:
    1. Rate: an in-memory sliding hour per account counts each answer that reaches the email step. The 21st is 429.
    2. In flight: an intent for the same UID already exists.
       - Equal answer: 204 if its step is `sent`, 504 if `sending`. No email.
       - Different answer: it waits for that one to settle up to `preSendBudget`, else 503 with `Retry-After` = its `NextTry`.
    3. Record the intent (`prepared`, `Ends`, `Sequence`, `Previous`).
    4. `Upgrade` when asked: `cards.Rewrap` with the invited address's key, then re-pin the row's packets (`cache.PinRows`). Step `upgraded`.
    5. Unless `NoReply`: `mail.Send` with a journal that writes `drafted` and `sending`.
       - `NotSent`: drop the intent, activity `reply-not-sent`, 502.
       - `Unknown`: keep the intent with `NextTry` = now + 30 s, activity `reply-outcome-unknown`, 504.
       - `Sent`: step `sent`, activity `reply-sent`.
    6. `PutAttendeeStatus(answer, now)`, then status 0 on each exception row, then `personal`, then read back and store (as `executePersonal`).
       - Success: remove the intent, 204.
       - A failure: keep it with `NextTry` = now + 30 s, activity `status-pending`, 204.
  - The REPLY: `From` = `AnswerWrite.From` with its address key, `To` = the organizer, `ProtonOrganizer` from `LookupRecipient(...).Internal`. Sent to a Proton organizer too: E20 15.6 shows the web app does.

- [ ] **Step 1: Write the failing tests** (end to end over CalDAV on the fake, the switch on).
  - `TestAnswerAcceptedExternal`:
    - 204;
    - `SentMail()` has one REPLY to the organizer with `PARTSTAT=ACCEPTED`;
    - `AttendeeCalls()` shows status 3 for the account's attendee;
    - the next GET serves `PARTSTAT=ACCEPTED`;
    - no intent is left, and the activity has `reply-sent`.
  - `TestAnswerProtonOrganizerUpgrades`: an `AddressKeyPacket` row. The upgrade comes before the mail, which comes before the attendees PUT. The REPLY carries `X-PM-PROTON-REPLY:true`. A second PUT (an alarm change) is not refused `pcb:untrusted-key`.
  - `TestReplyFromInvitedAlias` (Review Focus 4).
  - `TestAnswerReplyNotSent`: the send answers 422. 502 with `<pcb:reply-not-sent`, no attendee call, the draft deleted.
  - `TestAnswerOutcomeUnknown504`: the send stalls and the message GET fails. 504, no attendee call, the intent at `sending`.
  - `TestAnswerStatusWriteFails204`: the attendees PUT answers 503. 204, the intent at `sent`, activity `status-pending`.
  - `TestAnswerRateLimit`: the 21st answer within the hour is 429 with a `Retry-After` header; the 1st of the next hour passes (fake clock).
  - `TestAnswerEqualInFlightSendsNothing`.
  - `TestAnswerNoReplyRecordsOnly`.
  - `TestAnswerSeriesResetsExceptionRows`.
- [ ] **Step 2: Run them.** Run `go test ./internal/service/ ./internal/caldav/ -run 'Answer|ReplyFrom'`. Expected: FAIL.
- [ ] **Step 3: Implement** `answer` and `executeAnswer` as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`. Update `docs/thunderbird.md`, `docs/security.md` and SPEC §9.
- [ ] **Step 5: Commit.** Message: `✨ Answer an invitation from a calendar app: reply, then record`.

### Task 9: Resume, retry and settle in the background

**Files:**
- Modify:
  - `internal/service/answers.go`: worker, `settleAnswers`, `dropAnswers`;
  - `internal/service/serve.go`: start the worker with Serve and stop it with it;
  - `internal/service/hub.go`: `SetAnswers(off)` calls `dropAnswers`.
- Test: `internal/service/answers_test.go`

**Interfaces:**
- Consumes: Task 8's engine and Task 3's store.
- Produces:
  - `answerBackoff(attempt int) time.Duration`: 30 s, 2 min, 10 min, then 1 h.
  - `(*Local) settleAnswers(ctx)`: run at Serve's start (restart resume), then at the earliest `NextTry`. Per intent, in this order:
    - **Drop**, with activity `answer-dropped` and a reason, when:
      - the event ended;
      - the row is gone;
      - the organizer's SEQUENCE grew past `Sequence`;
      - the account's status on the row is neither `Previous` nor the answer (answered elsewhere, a newer answer settled).
    - **Then by step:**
      - `prepared`/`upgraded`: from the upgrade check (nothing has left);
      - `drafted`: `mail.Send` with the draft ID;
      - `sending`: `mail.Resolve`;
      - `sent`: the status write onward.
    - A status write that lands removes the intent with activity `status-recorded`.
    - `Unknown` or a failed write: `Attempts++`, `NextTry` = now + `answerBackoff`.
  - `(*Local) dropAnswers(ctx, reason string)`: removes every intent with one activity entry each. A foreground answer holding the answer lock finishes first: "a reply already in flight finishes".

- [ ] **Step 1: Write the failing tests.**
  - `TestAnswerTimedOutSendCompletesLater` (Review Focus 1): `HoldNext` on the send gives 504. Release the hold, advance 30 s. The status is written, `SentMail()` has exactly 1 entry, and an equal re-PUT is 204 with no new mail.
  - `TestRestartResumesEachStep`, table-driven over `prepared`, `upgraded`, `drafted`, `sending` (sent and not sent) and `sent`. Seed the store, start a new Local, and assert:
    - at most one mail in total;
    - never a mail for an intent whose draft reads sent;
    - the final row status.
  - `TestBackoffSchedule`: attempts at +30 s, +2 min, +10 min, +1 h, +1 h (fake clock and the call log).
  - `TestRetryDroppedWhenOrganizerUpdates` (Review Focus 3): `UpdateEvent` with SEQUENCE+1 and status 0. Dropped, no attendees PUT.
  - `TestRetryDroppedWhenEventEnds`, `TestRetryDroppedWhenRowGone`, `TestRetryDroppedWhenAnsweredElsewhere`.
  - `TestSwitchOffDropsPending`: two intents, two `answer-dropped` entries, no further call.
- [ ] **Step 2: Run them.** Run `go test ./internal/service/ -run 'TimedOutSend|Restart|Backoff|RetryDropped|SwitchOff'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Resume and retry answers until they settle`. Open pull request B into `feat/invitations` with Tasks 5 to 9.

## Pull request C (issue https://github.com/Barben360/proton-calendar-bridge/issues/121): the switch, activity and alerts in the CLI and pcb-ui — Tasks 10 and 11

### Task 10: Alerts, the activity and the CLI

**Files:**
- Modify:
  - `internal/service/health.go`: `Health.Answers`;
  - `internal/service/answers.go`: `AnswersView`;
  - `internal/service/hub.go`: `Answers`;
  - `internal/ctl/alerts.go`, `server.go`, `client.go`, `wire.go`;
  - `internal/cli/account.go`: `pcb account answers`, the `list` column and JSON;
  - `docs/commands.md`, `docs/troubleshooting.md`.
- Test: `internal/ctl/alerts_test.go`, `internal/cli/account_test.go`

**Interfaces:**
- Consumes: Tasks 3, 5, 9.
- Produces:
  - `Health.Answers []PendingAnswer \`json:"answers_pending,omitempty"\``, where `PendingAnswer{Title, Counterparty string; Stage string ("outcome-unknown"|"not-recorded"); Since, NextTry time.Time}`.
  - Alert codes `CodeAnswerOutcomeUnknown = "answer-outcome-unknown"`, `CodeAnswerNotRecorded = "answer-not-recorded"` and `CodeMailScopeMissing = "mail-scope-missing"`. Exact copy:
    - outcome unknown (error):
      - message: `pcb is checking whether your reply to "<title>" left: Proton did not say (Proton Mail's Sent folder shows it if it did)`;
      - fix: `nothing to do: pcb checks again by itself; pcb account answers off stops it`.
    - not recorded (a warning; an error when `Since` is 24 h old or more):
      - message: `your reply to "<title>" was sent, but Proton has not recorded your answer yet: pcb writes it again`;
      - fix: `nothing to do: pcb retries until the event ends; pcb account answers off stops it`.
    - mail scope missing (an error while `AnswersOn` and `MailAvailable` is false):
      - message: `Proton no longer lets pcb send email for this account: answers from your calendar apps are not sent`;
      - fix: `run pcb login; if it stays, run pcb account answers off`.
  - `service.AnswersView{On bool "on"; MailAvailable *bool "mail_available"; From string "from"; Activity []ActivityView "activity"}`, where `ActivityView{At time.Time "at"; Kind string "kind"; Title string "title"; Counterparty string "counterparty"; Text string "text"}` and `Text` reads `Kickoff: "accepted" sent to bob@partner.org`.
  - `(*Hub).Answers(ctx, selector) (AnswersView, error)`, ctl `GET /v2/accounts/{id}/answers`, `ctl.(*Client).Answers`.
  - CLI:
    - `pcb account answers [on|off]`: with no argument it prints the state and the activity, newest first, all 100; `--json` gives `AnswersView`;
    - `pcb account list` gets an `ANSWERS` column (`on`/`off`) and `answers` in `--json`.

- [ ] **Step 1: Write the failing tests.**
  - `TestAlertsAnswerOutcomeUnknown`.
  - `TestAlertsAnswerNotRecordedTurnsError`: a warning at 23 h 59 min, an error at 24 h.
  - `TestAlertsMailScopeMissingOnlyWhenOn`.
  - `TestAlertsClearWhenNoPending`.
  - `TestAccountAnswersJSON`: the envelope, `activity` newest first, the exact `text`.
  - `TestAccountAnswersOnExit10`: with mail denied, exit 10 and the exact message on stderr.
  - `TestAccountListAnswersColumn`.
- [ ] **Step 2: Run them.** Run `go test ./internal/ctl/ ./internal/cli/ -run 'Answer|MailScope'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`. Update `docs/commands.md` and `docs/troubleshooting.md` (the three alerts and what to do).
- [ ] **Step 5: Commit.** Message: `✨ Show answers, their activity and alerts in the CLI`.

### Task 11: The pcb-ui rows

**Files:**
- Modify:
  - `internal/ui/model.go`: `AccountView.Answers`, `AnswersFrom`, `MailAvailable`, `Activity`;
  - `internal/ui/bridge.go`: `SetAnswers`, polling `Answers`;
  - `internal/ui/desktop/account.go`: the INVITATIONS block;
  - `internal/ui/desktop/screenshots_test.go`: alice on, with two entries;
  - `docs/desktop.md`, `docs/assets/ui/*`.
- Test: `internal/ui/desktop/invitations_test.go`, `internal/ui/bridge_test.go`

**Interfaces:**
- Consumes: Task 10's `AnswersView` and ctl client; Task 5's `SetAnswers`.
- Produces: in `accountPane`, below Proton's setting row:
  - The row "Answer invitations from my calendar apps", a `toggle`. Its sub-line: `Your accept, maybe or decline in your calendar app, or through an agent, is emailed to the organizer from <from>.`
  - It is disabled with its reason as the sub-line:
    - signed out: `Sign in to answer invitations from your calendar apps.`;
    - `MailAvailable` false: `Proton does not let pcb send email for this account.`
  - Turning it on asks nothing more.
  - The RECENT ACTIVITY section: the last 10 entries, newest first, as `today 09:12  <text>` (`Mon 14:03` within the week, else `9 Dec`). It shows while the switch is on or entries exist.
  - No button acts on an event.

- [ ] **Step 1: Write the failing tests.**
  - `TestAnswersRowStates`: on, off, signed out and no mail. Assert the toggle's state and enabled flag, and the exact sub-line.
  - `TestActivityShowsTenNewestFirst`: 12 entries in, 10 labels out; the first is the newest.
  - `TestActivityHiddenWhenOffAndEmpty`.
  - `TestInvitationsBlockHasNoEventButton`: walk the objects; the only control is the toggle.
  - `TestBridgeSetAnswersError`: the exit-10 message is shown and the toggle reverts.
- [ ] **Step 2: Run them.** Run `go test ./internal/ui/... -run 'Answers|Activity|InvitationsBlock'`. Expected: FAIL.
- [ ] **Step 3: Implement** with the `group`, `groupRow`, `toggle` and `wrapped` helpers.
- [ ] **Step 4: Check.** The tests pass. Run `make screenshots` and look at `docs/assets/ui/account-light.png` and `account-dark.png` by eye. Update `docs/desktop.md`. Run `make lint test`.
- [ ] **Step 5: Commit.** Message: `💄 Show the answers switch and recent activity in the account pane`. Open pull request C into `feat/invitations` with Tasks 10 and 11.

## Pull request D (issue https://github.com/Barben360/proton-calendar-bridge/issues/122): MCP invitations — Tasks 12 and 13

### Task 12: Capabilities and `invitations_list`

**Files:**
- Modify: `internal/access/tokens.go` (`TokenCaps`), `internal/mcp/grant.go`, `internal/mcp/tools_read.go` (`readTools`, the new tool), `internal/cli/mcp_token.go` (help text), `docs/agents.md`
- Test: `internal/mcp/grant_test.go`, `internal/mcp/tools_read_test.go`, `internal/access/tokens_test.go`

**Interfaces:**
- Produces:
  - `CapRespond Capability = "respond"`: `invitation_respond`; implies `read`.
  - `CapUnconfirmedRespond = "unconfirmed-respond"`: implies `respond`.
  - `capOrder` puts them after `unconfirmed-delete`. `TokenCaps` gets both.
  - `Profile("full")` becomes `write,delete,respond,login,manage`.
  - A token file written before keeps its caps unchanged.
  - Tool `invitations_list` (cap `read`):
    - input `{account?, from?, to?, unanswered_only? bool}`; the default range is now to now + 90 days;
    - output `{invitations: [{event_id, etag, account, calendar_id, start, end, answer, unanswered, untrusted: {title, organizer}}]}`;
    - one entry per event: a series once, by its first upcoming occurrence, with the series' event_id (no RecurrenceID);
    - unanswered first, then by start;
    - built on `Occurrences` with `Invitations: InvitationsAll`, so it reads no mail.

- [ ] **Step 1: Write the failing tests.**
  - `TestParseCapsRespondImplications`: `unconfirmed-respond` gives `freebusy,read,respond,unconfirmed-respond`.
  - `TestFullProfileHasRespondNotUnconfirmed`.
  - `TestOldTokenWithoutRespond`: a token saved with `write,delete` loads, and `invitation_respond` is not listed for it.
  - `TestInvitationsListSeriesOnceUnansweredFirst`: a pending series of 4 occurrences, an accepted single and a pending single. Three entries; the two pending first; the series' `event_id` has no occurrence.
  - `TestInvitationsListUntrusted`: title and organizer under `untrusted`.
- [ ] **Step 2: Run them.** Run `go test ./internal/access/ ./internal/mcp/ -run 'Respond|FullProfile|OldToken|InvitationsList'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`. Update `docs/agents.md`.
- [ ] **Step 5: Commit.** Message: `✨ Add the respond capabilities and the invitations_list tool`.

### Task 13: `invitation_respond`

**Files:**
- Modify:
  - `internal/service/agenda.go`: `Agenda.RespondInvitation`;
  - `internal/service/answers.go`: the alarms rule;
  - `internal/mcp/tools_write.go`: the tool, elicitation and refusals;
  - `docs/agents.md`, SPEC §12.
- Test: `internal/mcp/tools_write_test.go`, `internal/service/answers_test.go`

**Interfaces:**
- Consumes: Task 8's `(*Local).answer`, Task 12's caps.
- Produces:
  - `Agenda.RespondInvitation(ctx, ref EventRef, answer mail.Answer, comment string) (RespondResult, error)`, where `RespondResult{Reply string "reply" ("sent"|"recorded-later"); Answer string "answer"}`.
    - It runs §6.3's effect through `answer`, with the alarms set by Proton's rule: `null` (the calendar's defaults) on accepted or tentative, `[]` on declined (`PUT …/personal`).
    - A ref with a `RecurrenceID` is `RefuseInvitationOccurrence`. A non-invitation is `RefuseInvitation`, reason "the event is not an invitation".
  - Tool `invitation_respond` (cap `respond`), with input `{event_id, answer: accepted|tentative|declined, comment?}` (comment at most 500 characters).
  - Order of checks (as `event_delete`):
    1. `mayActUnasked` with `CapUnconfirmedRespond`; the refusal reason is `pcb:unconfirmed-respond`.
    2. The switch off: refused, message exact: `answering invitations is off for this account: pcb account answers on`.
    3. MCP read-only: the existing writable refusal.
    4. Elicitation `confirm_respond`, with the prompt `Answer "<title>" from <organizer> with <answer>? pcb emails your answer to the organizer from <from>.`; declined, nothing is done.
    5. Run.
  - The service errors map 502, 504 and 429 to tool errors, each carrying its pcb code and Retry-After.
  - `comment` goes in the REPLY's `COMMENT` only. The attendees PUT carries none: the shape of Proton's `Comment` is unmeasured (see the report).

- [ ] **Step 1: Write the failing tests.**
  - `TestRespondAsksAndSends`: a form-capable client, the elicitation accepted. One REPLY, status 3, `reply: "sent"`.
  - `TestRespondDeclinedElicitationDoesNothing`: no mail, no attendee call.
  - `TestRespondNoFormRefused` and `TestRespondUnconfirmedGrant`.
  - `TestRespondSwitchOffRefused`: the exact message.
  - `TestRespondReadOnlyRefused`.
  - `TestRespondOccurrenceRefused`.
  - `TestRespondAlarmsRule`: accepted gives `Notifications: null` in the personal call; declined gives `[]`.
  - `TestRespondCommentInReply`: `COMMENT` is in the ICS; the attendee call has no `Comment`.
- [ ] **Step 2: Run them.** Run `go test ./internal/mcp/ ./internal/service/ -run 'Respond'`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`. Update `docs/agents.md` and SPEC §12.
- [ ] **Step 5: Commit.** Message: `✨ Let agents answer invitations, with the person's confirmation`. Open pull request D into `feat/invitations` with Tasks 12 and 13.

## Pull request E (issue https://github.com/Barben360/proton-calendar-bridge/issues/124): the live check and decision 0025 — Task 14

### Task 14 (live): answering, end to end

**Files:**
- Modify: `spec/HUMAN-CHECKS.md` (new step 16), `spec/experiments/E21-answer-transport-live.md` (end-to-end results)
- Create: `spec/decisions/0025-invitations.md`
- Modify: `spec/decisions/INDEX.md`, SPEC §3 (invitations and RSVP leave "Not planned"), `README.md` (what pcb does), `spec/OPEN.md` (F1, F3, the occurrence answer, Comment in the attendees PUT, PGP organizers)

- [ ] **Step 1: Write HUMAN-CHECKS step 16.** Each action is timed in UTC; the counterparties are named by role; addresses come only from `~/.config/pcb-live/`.

  **Agent alone**: `pcb serve` on the test account; the existing session if valid, else one login with the author's `--extra-login`.
  - `pcb account answers on`.
  - The external organizer (the Google Calendar connector) invites the test account. The agent then answers through pcb's MCP `invitation_respond` on that test instance, never the author's own pcb. It reads the REPLY and the Google event's attendee status through the Gmail and Google Calendar connectors, and the row through `pcb-lab probe invitation-rows`.
  - The same for a weekly series. Check that its exception rows are reset and that an occurrence answer is refused.
  - `pcb account answers off`. Check that the OPTIONS header loses `calendar-auto-schedule`.

  **Author**:
  - The Proton organizer sends an invitation; the author reads the Proton organizer's inbox for the REPLY.
  - In Thunderbird (the author's GUI), on the per-account URL:
    - accept from the invitation bar, then change to maybe;
    - "Do not send a response", which must record with no mail;
    - check that a meeting the account organises still gets Thunderbird's own iMIP email (`SCHEDULE-AGENT=CLIENT`), and that the parameter is never written back.
- [ ] **Step 2: Run it** (the agent's parts; the author's when the author is present). Record the results, redacted.
- [ ] **Step 3: Write decision 0025** (design §2 to §6.5 as built, E20 and E21 as evidence), and update SPEC §3, the README and `spec/OPEN.md`.
- [ ] **Step 4: Check and commit.** Grep the diff for `@` and long hex runs; none may be an address or an ID. Message: `📝 Record the live check of answering invitations and decision 0025`. Open pull request E into `feat/invitations`.

## After this plan

- `feat/invitations` reaches `main` once F1 is decided by the author (https://github.com/Barben360/proton-calendar-bridge/issues/132) and Task 14 passes.
- Phase 3 starts with its own design (https://github.com/Barben360/proton-calendar-bridge/issues/125).
