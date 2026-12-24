# Invites 3c (invite guests from calendar apps) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** with the account's invites switch on, a calendar app's save of a meeting the account organises adds, updates and removes guests in Proton and emails them, exactly once, during the save.

**Architecture:** The planner stays pure. When a save would tell guests something it returns, beside its operations, an `InviteWrite`: the emails to send and the content to write once they left. `PutObject` and `DeleteObject` then hand over to an invitation run (`invites.go`), built like `Local.answer`: it takes the account's sending turn, asks Proton for the guests' canonical addresses and keys, takes the calendar's lock, plans again on fresh rows, records a journal (`invites.sealed`), sends with `mail.Send`, and writes. A background loop finishes what a crash or a lost answer left.

**Tech Stack:** Go; `internal/service`, `internal/store`, `internal/proton/{events,mail,cards}`, `internal/ical`; the fake Proton `internal/proton/protontest`.

**Spec:** `spec/designs/2026-12-20-invites-design.md` §5 to §9 (§5's CLI and §12 are https://github.com/Barben360/proton-calendar-bridge/issues/171); `spec/experiments/E24-organizer-live.md`; `spec/experiments/raw/2026-12-20-organizer-flows.md`. The run it is modelled on: `internal/service/answers.go`, `answerloop.go`, decision 0025.

**Not in this plan:** the CLI command, the pcb-ui row, the alerts' display and the activity's wording (171); the scheduling inbox, outbox and `calendar-auto-schedule` (127); agents (172). Until 171 nothing user-facing turns the switch on, so each pull request can reach main and be released without changing anything for anybody.

## Global Constraints

- **Off means unchanged.** With the switch off, or on a request that is not on the account's own URLs (`viaAccountURL`), every body, refusal, ETag and Proton call is today's.
- The switch needs answers on; turning answers off turns invites off (§5).
- **Exactly once**: an email is journalled before its send, `mail.Send` is called at most once per email from `Sending` on, and a lost outcome is read back (`mail.Resolve`), never sent again (decision 0025).
- **Once any email has surely left, Proton is written** (§8), unless a newer change was made in Proton meanwhile (P2). Before that, nothing is.
- Order (§7.1): a new meeting or exception is created without `ATTENDEE`, then the emails, then the guests; a change sends, then writes; a delete sends, then deletes.
- Emails of a save, in this order: CANCEL to the removed, REQUEST to those who stay, REQUEST to the added (§7.2). At most three, but for the case ruled in P6.
- `X-PM-SESSION-KEY` is never sent (`InviteEvent.SessionKey` nil) [live, E24a].
- A guest's token is `mail.AttendeeToken(uid, canonical)`, `canonical` from `mail.CanonicalEmails` [live, E24a F1]. A stored line keeps its stored token.
- Statuses: 0 needs action, 1 tentative, 2 declined, 3 accepted. They reset to 0 only when the time, all-day or the rule changes, which also raises SEQUENCE by one.
- Refusals: `pcb:guest-unreachable`, `pcb:too-many-guests`, `pcb:invites-move`, `pcb:invites-address` 403; `pcb:invitation-not-sent` 502; `pcb:invitation-outcome-unknown` 504; `pcb:invitation-in-flight` 503; `pcb:too-many-invitations` 429, the last two with `RetryAfter`.
- Rate: 30 invitation emails an hour, 300 recipients a day, per account, apart from the replies' 20. Retries of a write: 30 s, 2 min, 10 min, hourly (`answerBackoff`).
- A refusal's `Reason` and every log line hold no event content and no address, but `pcb:guest-unreachable`, whose reason names the guest's address (§7.2): it goes to the client, never to the log.
- Never copy from WebClients (GPL). No address or ID of the author or the counterparties anywhere. Tests bite, against the fake, never the network. Gitmoji subjects. Gate before each pull request: `make lint test` and `GOOS=windows go vet ./...`.

## Rulings of this plan

Where the design leaves the builder a choice, or the code showed a gap. Each is the author's to overturn.

| # | Ruling | Why | If wrong |
|---|---|---|---|
| P1 | The plan is made twice: once to know whether and whom to email, once under the calendar's lock after the network lookups. A difference in whom to email is 412 | The planner makes no network call, and a slow lookup must not hold the calendar's lock. The answer engine does the same | A client retries a save |
| P2 | The journal keeps the content to write (the normalised body, SEQUENCEs set), not the sync operations; a retry plans it again on the rows Proton holds then | Operations are sealed to row IDs and keys that may have changed | Narrowed: a change that guests see, made in Proton's web app between the email and the write at a SEQUENCE at or above the one the emails say, wins: nothing is written, and the activity says so. A lower one, or one made on a row without guests, which told nobody, is overwritten by what guests were told, and the activity says that too. That the web app raises SEQUENCE and emails the guests is read from source, not measured |
| P3 | The calendar's lock is held from the second plan to the write | Another save or a sync pass between the email and the write would need a merge | That calendar's sync waits for the whole run, the create, the emails and the write: about 470 s at most, with Proton at its slowest (SPEC §8.1's sum, less the lookups, the turn and the first preparation). Another save there gets 503 after its 20 s |
| P4 | `SCHEDULE-AGENT=CLIENT` or `NONE` on an added guest is stored on its `ATTENDEE` line and served back | RFC 6638 §7.1 is about the guest, not one save; not stored, the next save would email them | A parameter Proton's web app may drop on its own edit: that guest is then emailed |
| P5 | Between this plan and 172, an agent's change to a meeting with guests saves without telling them, as today | §11's `invite` capability does not exist yet | Said in the pull request |
| P6 | One occurrence changed or deleted together with the series' guests in one PUT sends the series' emails first, then the occurrence's, each group counted apart | The design describes each alone; clients may send both in one body | At most six emails in one save |
| P7 | `RemovedAttendeeAddresses` (a list of addresses) and `CancelledOccurrenceContent` (a list of card parts without `Author`: the occurrence's shared signed part) are read from source, not measured (E24a, "Not measured") | They need the write path to be probed | E24b steps 4 and 5 (remove a guest, delete an occurrence) must pass before a release ships 171's switch, and the live checks below be made |

Live checks to add to E24b (P7), each on what the code assumes today:

- What the canonical lookup answers for a malformed address, and for one that does not exist.
- What a send answers when the calendar's address is disabled while pcb serves.
- Whether Proton changes a row's `ModifyTime` by itself after a create: the row's ETag would change, and the undo of a new meeting would take it for edited.
- Whether Proton accepts an exception row that is kept and matches no date of a new rule.

## Review Focus

1. **A calendar app that repeats its PUT** (a timeout, then the same body): one email, and the second answer is success. Test: Task 6 `TestInviteRepeatedPutSendsOnce`.
2. **The switch turned on while an app holds copies served with `SCHEDULE-AGENT=CLIENT`**: its save under the old ETag is refused (412) rather than saved with guests nobody emails. Test: Task 2 `TestInvitesSwitchChangesETagsOfOrganisedMeetings`.
3. **The person is on their own guest list, or a guest is there twice under two spellings** (Gmail with and without dots): one email each, none to oneself. Test: Task 4 `TestPlanInviteFiltersOwnAndDuplicates`.
4. **pcb killed between the email and the write**: at the next start the guests are in Proton, and nobody is emailed again. Test: Task 8 `TestInviteRestartAtEachStep`.
5. **Dragging a meeting several times in a minute**: each save settles before the next, SEQUENCE rises each time, and no guest is left on an older time. Test: Task 6 `TestInviteSuccessiveMoves`.

---

## Pull request 1: groundwork (Tasks 1 to 3)

### Task 1: The sync fields for guests

**Files:**
- Modify: `internal/proton/events/write.go` (`Body`), `internal/proton/protontest/sync.go`, `internal/proton/mail/calls.go`
- Test: `internal/proton/events/write_test.go`, `internal/proton/protontest/sync_test.go`, `internal/proton/mail/calls_test.go`

**Interfaces:**
- Produces:
  - `events.Body.RemovedAttendeeAddresses []string` and `events.Body.CancelledOccurrenceContent`, of the element type of `WireEvent.SharedEventContent`; both omitted when empty.
  - `func mail.RecipientLimit(ctx context.Context, c *api.Client) (int, error)`: `MailSettings.RecipientLimit` of `GET /mail/v4/settings`; 100 when absent or not positive.
  - The fake: `RemovedAttendeeAddresses` accepted on an update when each address was a guest of the row before it, by canonical address (the fake keeps each row's guests as `AddedProtonAttendees` and the sent emails named them), else 2001; `CancelledOccurrenceContent` accepted on a master's update when its one part is signed by the row's author, else 2001; `RecipientLimit` in its mail settings (`Options.RecipientLimit`, 100).

- [ ] **Step 1: Write the failing tests**

```go
func TestBodyOmitsGuestFieldsWhenEmpty(t *testing.T) {
	// json.Marshal(events.Body{}) holds none of "AddedProtonAttendees",
	// "RemovedAttendeeAddresses", "CancelledOccurrenceContent"
	// with RemovedAttendeeAddresses{"bob@example.org"}: exactly ["bob@example.org"]
}
func TestRecipientLimit(t *testing.T) {
	// 25 -> 25; 0 and absent -> 100; a 500 -> error
}
// protontest, in the table of refused bodies:
//   "a removed guest the row never had" -> 2001
//   "a cancelled occurrence with an unsigned part" -> 2001
```

- [ ] **Step 2: Run** `go test ./internal/proton/...` — expected: the new tests fail to compile, then fail.
- [ ] **Step 3: Implement** the fields, `RecipientLimit` and the fake's checks.
- [ ] **Step 4: Run** `go test ./internal/proton/...` — expected: PASS.
- [ ] **Step 5: Commit** `✨ Carry removed guests and cancelled occurrences in a sync`

### Task 2: The invites switch

**Files:**
- Modify: `internal/store/state.go`, `internal/service/hub.go`, `internal/service/api.go` (`AccountInfo`), `internal/service/render.go`, `internal/service/objects.go`, `internal/service/write.go` (`writeDefaults`), `internal/service/writeplan.go` (`Defaults`)
- Test: `internal/service/hub_test.go`, `internal/service/render_test.go`

**Interfaces:**
- Produces:
  - `store.State.Invites bool` (`json:"invites,omitempty"`), `service.AccountInfo.Invites bool` (`json:"invites"`).
  - `func (h *Hub) SetInvites(ctx context.Context, selector string, on bool) (AccountInfo, error)`: on needs answers on (else exit 2, hint "turn answering on first: `pcb account answers on`") and mail (`needMail`, as `SetAnswers`).
  - `Hub.SetAnswers(…, false)` writes both switches off in one state write.
  - `func (l *Local) switches(ctx context.Context) (answers, invites bool)`: both switches as `state.json` holds them now, read once; invites only with answers on and `viaAccountURL`; unreadable is both off.
  - `calKeys.view(answers, invites bool)`: a third view with its own mark in the settings hash. In it, a meeting the account organises renders without the forced `SCHEDULE-AGENT=CLIENT`.
  - `Defaults.Invites bool`, set by `writeDefaults` as `Answers` is (switch and `viaAccountURL`), and only in a calendar pcb can invite from (`canInvite`: writable and the account's own).

- [ ] **Step 1: Write the failing tests**

```go
func TestSetInvitesNeedsAnswersAndMail(t *testing.T) {
	// answers off -> exit 2, state unchanged; answers on, mail 403/9101 -> MustAct, unchanged
	// both fine -> AccountInfo.Invites true
}
func TestAnswersOffTurnsInvitesOff(t *testing.T) {
	// after SetAnswers(false): state.json has neither; SetAnswers(true) does not bring invites back
}
func TestInvitesSwitchChangesETagsOfOrganisedMeetings(t *testing.T) {
	// seed a meeting organised by the account with two guests
	// answers on: served ATTENDEEs carry SCHEDULE-AGENT=CLIENT, ETag e1
	// invites on: none does, ETag e2 != e1; a PUT If-Match e1 -> 412, no sync call, SentMail empty
}
func TestInvitesOffIsUnchanged(t *testing.T) {
	// answers on, invites off: ETag, body and sync token equal those served before the switch existed
	// (golden of the existing answers-on render test)
}
```

- [ ] **Step 2: Run** `go test ./internal/service -run 'Invites|SetAnswers'` — expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/service ./internal/store ./internal/ctl` — expected: PASS.
- [ ] **Step 5: Commit** `✨ Add the invites switch to the account's state`

### Task 3: The journal

**Files:**
- Create: `internal/store/invites.go`, `internal/store/invites_test.go`
- Modify: `internal/store/layout.go`, and logout and account removal wherever `answers.sealed` is wiped (`grep -rn 'answers.Wipe\|answers.sealed' internal`)

**Interfaces:**
- Produces, in `store`:

```go
type InviteStep string // "prepared", "created", "sending", "told", "written"

type InviteEmail struct {
	Kind         string   // "cancel" | "update" | "invitation"
	To           []string // addresses, as the body spells them
	RecurrenceID *int64   // nil: the series or the single meeting
	Subject, Body string
	ICS          []byte
	DraftID      string
	SendAt       time.Time
	Outcome      string // "" not tried | "drafted" | "sending" | "sent" | "not-sent" | "unknown"
}

type InviteRun struct {
	ID, CalendarID, UID, Name, Title, From string
	Step      InviteStep
	Emails    []InviteEmail
	Body      []byte   // the object to write, normalised, SEQUENCEs set; nil: delete it
	Known     []string // the UID's rows before the run, recorded at "prepared": after a create whose answer was lost, any other row without guests is the run's own
	Created   []string // rows made for the occasion, deleted if nothing leaves
	Dropped   []string // guests added whose invitation did not leave
	Started, NextTry, Ends time.Time
	Attempts  int
}

type NotTold struct {
	CalendarID, UID, Title, Email string
	RecurrenceID *int64 // the occurrence the guest was not told about; nil: the series or the single meeting
	Added        bool   // being added, their invitation did not leave, so not in Proton: only feeds the alert ("add them again")
	Since, Ends  time.Time
}

type InviteLog struct { Runs []InviteRun; NotTold []NotTold; Cancelled []Cancelled; Sent []SentCount } // Cancelled: Task 6; Sent: the rate, so a restart keeps it
type SentCount struct { At time.Time; Recipients int }

func NewInvites(stateDir string, s seal.Sealer) *Invites // Load, Update, Wipe as Answers; invites.sealed, invites.lock, aad "pcb-invites/v1/"
```

- New `ActivityKind`s in `answers.go`'s list, written to the same activity log: `invitation-sent`, `update-sent`, `cancellation-sent`, `invitation-not-sent`, `invitation-outcome-unknown`, `invitation-not-recorded`, `guests-not-told`; `ActivityEntry` gains `Guests []string`.

- [ ] **Step 1: Write the failing tests**: `TestInvitesRoundTrip` (every field survives), `TestInvitesUnreadableFailsClosed` (wrong key is `seal.ErrNoKey` or `ErrCorrupt`, never an empty log), `TestInvitesUpdateDropsOldCounts` (a `SentCount` older than 24 h is gone after any `Update`), `TestLogoutWipesInvites`.
- [ ] **Step 2: Run** `go test ./internal/store ./internal/service -run Invites` — expected: FAIL.
- [ ] **Step 3: Implement** on `sealedFile`, as `answers.go`.
- [ ] **Step 4: Run** the same — expected: PASS.
- [ ] **Step 5: Commit** `✨ Keep a sealed journal of invitations`, then the gate and pull request 1.

---

## Pull request 2: one meeting (Tasks 4 to 6)

### Task 4: Plan the guests of a meeting

**Files:**
- Create: `internal/service/inviteplan.go`, `internal/service/inviteplan_test.go`
- Modify: `internal/service/writeplan.go` (`WritePlan`, `Defaults`, `create`, `update`, `Plan`, `PlanDelete`), `internal/ical/write.go`

**Interfaces:**
- Consumes: `Defaults.Invites` (Task 2), `Body.RemovedAttendeeAddresses` (Task 1).
- Produces:

```go
// In WritePlan: Invite *InviteWrite // nil: nobody is to be told; Ops are today's
type InviteWrite struct {
	Groups []InviteGroup // in sending order
	Before []events.Op   // sent before the emails: the rows created without guests
	Body   ical.Incoming // what is written once told: guests, tokens' lines, SEQUENCEs
	Delete bool
	Ends   time.Time     // lastEnd: when the journal stops trying
}
type InviteGroup struct {
	Kind         mail.InviteKind
	Update       bool // a REQUEST to guests who stay
	To           []string
	RecurrenceID *int64
	Changed      []mail.Field
	Events       []ical.Component // master then exceptions, or one occurrence
}
// In Defaults:
//   Canonical func(email string) string // nil: the first plan, case-folded addresses stand in
//   Organizer gpa.Address               // the calendar's address (Access.AddressID)
func ical.VisibleChanges(stored, incoming Component) (fields []string, reschedules bool)
```

- `VisibleChanges`: `SUMMARY`, `LOCATION`, `DESCRIPTION`, `X-PM-CONFERENCE-ID`, `X-PM-CONFERENCE-URL`, start, end, all-day, `RRULE`, by meaning as `IsSharedSignedChange` compares; `reschedules` is true for time, all-day and `RRULE`, never for an `EXDATE` alone.
- A meeting is organised when the calendar is the account's own and its ORGANIZER is absent or `Defaults.Own`; the plan sets it to `Defaults.Organizer` with its display name as `CN`.
- `planMeeting` handles §7.2's rows for a single meeting: new, visible change, guests added, removed, all removed, nothing visible, deleted; and a meeting that has ended (§7.2, last bullet), which plans `Ops` with its guest changes and no `Invite`.

- [ ] **Step 1: Write the failing tests** (pure, on `Plan` and `PlanDelete`; one table row each, the group list written out as `kind:to[:changed]`)

```go
func TestPlanInvite(t *testing.T) {
	// new, guests B C                 -> Before: one create, no ATTENDEE, IsOrganizer 1; request:B,C
	// title changed, guests same      -> update:B,C:title; SEQUENCE stored; statuses kept
	// moved one hour                  -> update:B,C:time;  SEQUENCE stored+1; statuses 0
	// add D                           -> request:D alone; B, C keep token, status and comment
	// add D and move                  -> update:B,C:time, then request:D
	// remove C                        -> cancel:C, SEQUENCE stored; RemovedAttendeeAddresses [C]
	// remove C, add D, new title      -> cancel:C, update:B:title, request:D, in that order
	// remove all                      -> cancel:B,C; the row stays, no ATTENDEE, no status
	// only an alarm, TRANSP, X-MOZ-*, DTSTAMP or B's PARTSTAT -> Invite nil
	// deleted                         -> cancel:B,C with SEQUENCE stored+1; Delete
	// ended yesterday: moved within the past, or deleted -> Invite nil, Ops set
	// ended yesterday, moved to tomorrow                 -> update:B,C:time
}
func TestPlanInviteFiltersOwnAndDuplicates(t *testing.T) {
	// guests: the organizer (CHAIR), an alias of the account, "Bob.B@gmail.com", "bobb@gmail.com"
	// Canonical drops Gmail dots -> To == ["Bob.B@gmail.com"], one ATTENDEE, one token (canonical)
}
func TestPlanInviteOrganizer(t *testing.T) {
	// no ORGANIZER, or another of the account's addresses -> the calendar's address, CN its name
	// a foreign ORGANIZER with guests -> pcb:invitation; a calendar shared with the account -> as today
}
func TestPlanInviteScheduleAgent(t *testing.T) {
	// D added with SCHEDULE-AGENT=CLIENT: stored with it, in no group; next title change: still in none
}
func TestPlanInviteOffIsToday(t *testing.T) {
	// Defaults.Invites false: each case above gives today's refusal or Ops, Invite nil
}
```

- [ ] **Step 2: Run** `go test ./internal/service -run PlanInvite` — expected: FAIL.
- [ ] **Step 3: Implement.** Added guests are written as `ATTENDEE;CN=…;ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=…`, without `PARTSTAT`; a `ROLE=OPT-PARTICIPANT` the client sends is kept.
- [ ] **Step 4: Run** `go test ./internal/service ./internal/ical` — expected: PASS, today's planner tests unchanged.
- [ ] **Step 5: Commit** `✨ Plan whom a save must tell`

### Task 5: The refusals before anything is sent

**Files:**
- Create: `internal/service/invites.go`, `internal/service/invites_test.go`
- Modify: `internal/service/write.go` (`PutObject`, `deleteObject`), `internal/service/writeplan.go` (codes)

**Interfaces:**
- Consumes: `InviteWrite` (Task 4), `store.Invites` (Task 3), `mail.CanonicalEmails`, `mail.LookupRecipient`, `mail.RecipientLimit`.
- Produces:
  - `func (l *Local) invite(ctx context.Context, calID, name, uid string, in *ical.Incoming, cond Precondition) (PutResult, error)`; `in` nil is a delete. Called with the calendar's lock released, as `declineAndDelete` is.
  - `type guestBook struct { canonical map[string]string; recipients map[string]mail.Recipient; unreachable map[string]bool }`
  - `func (l *Local) guests(ctx context.Context, emails []string) (guestBook, error)`: canonical addresses in calls of at most 50, then at most 8 lookups at once; `mail.ErrUnreachable` marks the guest, any other error is returned.
  - The codes of Global Constraints as `Refuse*` constants, each a `*WriteRefusal` with its `Status`.

- [ ] **Step 1: Write the failing tests** (rig: `newAnswerRig` with both switches on; every case also asserts no email, no sync call and an empty journal)

```go
func TestInviteRefusals(t *testing.T) {
	// an added guest SetUnreachable                 -> 403 pcb:guest-unreachable, reason names it
	// 101 guests; RecipientLimit 100                -> 403 pcb:too-many-guests
	// a UID with guests held by another calendar    -> 403 pcb:invites-move
	// the calendar's address inactive               -> 403 pcb:invites-address
	// 30 emails counted within the hour             -> 429 pcb:too-many-invitations, RetryAfter to the oldest's hour
	// 299 recipients today, 2 guests                -> 429
	// an unsettled run of the same UID              -> 503 pcb:invitation-in-flight, RetryAfter its next try
	// canonical lookup 500                          -> 503, as any unavailable Proton
	// the switch turned off while waiting its turn  -> 412
	// a guest added in the web app between the plans-> 412
}
func TestInviteUnreachableGuestWhoStays(t *testing.T) {
	// B unreachable, title changed: REQUEST to C alone, saved; removing B: no email, saved
}
func TestInviteUnreachableNeverLogged(t *testing.T) { /* the log holds no "@" */ }
```

- [ ] **Step 2: Run** `go test ./internal/service -run TestInvite` — expected: FAIL.
- [ ] **Step 3: Implement** in this order: turn (`lockAnswers`: one sending run per account, replies included), switch read again, unsettled run, lookups, `beginWrite`, second plan (`preparePut` or `prepareDelete` with `Canonical` set), limit, move, address, rate, `sendable`.
- [ ] **Step 4: Run** the same — expected: PASS.
- [ ] **Step 5: Commit** `✨ Refuse an invitation pcb cannot deliver before it starts`

### Task 6: Send, then write

**Files:**
- Modify: `internal/service/invites.go`, `internal/service/write.go` (time budgets), `internal/caldav/write.go` only if `MaxWriteDuration` changes name
- Test: `internal/service/invites_test.go`, `internal/caldav/write_test.go`

**Interfaces:**
- Consumes: `invite`, `guestBook` (Task 5), `mail.BuildInvite`, `mail.Send`, `mail.Resolve`.
- Produces:
  - `const inviteSend = 90 * time.Second`: one budget for the save's emails; `MaxWriteDuration` covers it.
  - `func (l *Local) runInvite(ctx context.Context, w *write, run *store.InviteRun, p InviteWrite, book guestBook) error`: from the journal's first record on; detached from the caller (`context.WithoutCancel`), as an answer's run.
  - `func (l *Local) writeInvited(ctx context.Context, w *write, run *store.InviteRun, book guestBook) error`: plans `run.Body` on the rows as read now, without emails, `run.Dropped` left out, and executes it; Task 8 calls it again.
  - `Body.AddedProtonAttendees` for each added guest of the internal scheme: `cards.SessionKeyPacket(shared *crypto.SessionKey, to *crypto.KeyRing) (string, error)`, new, moved from the probe's inline code.

What each outcome does is design §8's table, row by row:

- [ ] **Step 1: Write the failing tests**

```go
func TestInviteEndToEnd(t *testing.T) {
	// PUT a new meeting with a Proton and an external guest: 201
	// calls in order: sync (create, no guest), send, sync (guests)
	// one SentMail to both; the ICS has X-PM-SHARED-EVENT-ID of the created row, no X-PM-SESSION-KEY
	// AddedProtonAttendees: the Proton guest alone (the fake opens its packet)
	// the emailed SEQUENCE equals the stored one; journal empty; activity invitation-sent, 2 guests
}
func TestInviteOutcomes(t *testing.T) {
	// first email refused (422)                 -> 502; created row deleted; nothing else sent; activity
	// first email's answer lost, draft unsent   -> 504; nothing written; run kept at "sending"
	// first email's answer lost, draft sent     -> success, as sent
	// CANCEL left, update refused               -> 204; written; B in NotTold and activity
	// update left, invitation to D refused      -> 204; D absent from the row and from AddedProtonAttendees
	// all left, the sync answers 500, rows old  -> 204; run kept at "told", NextTry +30 s
	// delete: CANCEL refused                    -> 502, the event is still there
	// delete: CANCEL left, delete answers 500   -> 204, run kept
}
func TestInviteRepeatedPutSendsOnce(t *testing.T) {
	// the client gives up during the send (ctx cancelled) and PUTs the same body: one SentMail, success
}
func TestInviteSuccessiveMoves(t *testing.T) {
	// three moves in a row: SEQUENCE 1, 2, 3 emailed and stored; the last email has the last time
}
func TestInviteNotToldIsToldNext(t *testing.T) {
	// B not told of a move; a later title change emails B with the current version and clears NotTold
	// removing B, deleting the meeting, or its end clears it too
}
```

`internal/caldav`: `TestPutInvitationFailureStatuses`: 502 and 504 reach the client with their `pcb:` element, 429 and 503 with `Retry-After`.

- [ ] **Step 2: Run** `go test ./internal/service ./internal/caldav -run Invit` — expected: FAIL.
- [ ] **Step 3: Implement.** A guest in `NotTold` who stays is added to the update group of any save that sends something; a save that sends nothing leaves them.
- [ ] **Step 4: Serve** `SCHEDULE-STATUS=5.1` on the `ATTENDEE` of each `NotTold` guest; the ETag changes when one is added or cleared, and so does the calendar's sync token, or no client would read the meeting again. Tests: `TestNotToldGuestIsServed`, `TestNotToldMovesTheSyncToken`.
- [ ] **Step 5: Run** the same — expected: PASS.
- [ ] **Step 6: Commit** `✨ Email the guests of a meeting during its save`, then the gate and pull request 2.

Ruled while it was built, beside the text above:

- A run taken up again asks for four drafts at most without Proton saying whether it made them, then gives up what is left to send: each may stay in Proton Mail. Test: `TestInviteTakenUpWithDraftsUnanswered`.
- The journal keeps the UID and the SEQUENCE of a deleted meeting's cancellation until the meeting is over, a year for a series without end. A new meeting of that UID, an app's Undo, starts one above it, or the guests' calendars would keep it cancelled. Test: `TestInviteAfterACancellationIsNewer`.
- An unfinished run refuses any other save of its meeting, whatever the URL and the switches, an agent's included. Test: `TestInviteInFlightWhoeverSaves`.
- A journal that cannot be opened refuses only the saves of an event with guests, with invites on. Test: `TestInviteJournalUnreadable`.
- A meeting whose cancellation cannot be written (a time zone pcb does not know) is deleted without telling its guests, and the activity names them. Test: `TestInviteUnwritableEmail`.

---

## Pull request 3: series, restarts, documents (Tasks 7 to 9)

### Task 7: Series and single occurrences

**Files:**
- Modify: `internal/service/inviteplan.go`, `internal/service/invites.go`
- Test: `internal/service/inviteplan_test.go`, `internal/service/invites_test.go`

**Interfaces:**
- Consumes: `InviteGroup.RecurrenceID`, `Body.CancelledOccurrenceContent`, `ical.OccurrenceAt`.

What Task 6 leaves to settle here:

- `PlanTold` keeps every exception row the body does not hold, as one made in Proton meanwhile: the rows a save deletes on purpose must travel in the run.
- `Stub` and `undoCreate` cover one create, a new meeting's. An exception created before its email needs its own.
- Six emails (P6) make about 27 records of the journal, at up to 10 s each: more than `MaxWriteDuration` allows.
- A save that changes nothing visible on a series with exceptions (an alarm, `TRANSP`) must not be refused.
- Each event of a series' email has the shared event ID of its own row; `writeEmails` gives them all the group's.
- A series whose only attendee is the account under another spelling has no guests.
- The SEQUENCE kept from a deleted meeting's CANCEL is read for a new meeting only: one made again without guests (invites off, a compatibility URL, Proton's web app) and given guests later must start above it too.

- [ ] **Step 1: Write the failing tests**

```go
func TestPlanInviteSeries(t *testing.T) {
	// weekly series, guests B C, one moved occurrence X
	// move the series            -> update:B,C:time; Events: master then X
	// occurrence Y moved (new)   -> Before: exception created without ATTENDEE; update:B,C with RECURRENCE-ID Y,
	//                               no RRULE; then its guests, every Proton guest in AddedProtonAttendees
	// X changed again            -> update:B,C with RECURRENCE-ID X, then its row
	// X's alarms only            -> Invite nil
	// EXDATE for Y               -> cancel:B,C with RECURRENCE-ID Y, SEQUENCE its own +1; no REQUEST;
	//                               CancelledOccurrenceContent set, B being a Proton guest
	// EXDATE for X               -> the same, and X's row deleted
	// EXDATE for a past date     -> Invite nil
	// add D                      -> request:D with master and X; D is on X's row too
	// remove C                   -> one cancel:C, no RECURRENCE-ID; C gone from X's row
	// D on occurrence Y alone    -> pcb:attendee-change
	// RRULE gains UNTIL          -> update:B,C:time, SEQUENCE +1
	// series deleted             -> one cancel:B,C, no RECURRENCE-ID
	// add D and move Y at once   -> request:D, then update:B,C with RECURRENCE-ID Y (P6)
}
```

End to end: `TestInviteMoveOccurrence` and `TestInviteDeleteOccurrence` (order of the calls, the guests' ICS, the rows left).

- [ ] **Step 2: Run** `go test ./internal/service -run 'Series|Occurrence'` — expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/service` — expected: PASS.
- [ ] **Step 5: Commit** `✨ Tell guests about one occurrence or the whole series`

### Task 8: What a crash or a lost answer leaves

**Files:**
- Create: `internal/service/inviteloop.go`, `internal/service/inviteloop_test.go`
- Modify: `internal/service/hub.go` (`SetInvites` off), `internal/service/health.go`, `internal/service/api.go`

**Interfaces:**
- Produces:
  - `func (l *Local) startInvites(ctx context.Context) func()`, beside `startAnswers`; on start it takes every run, then each at its `NextTry`.
  - `func (l *Local) resumeInvite(ctx context.Context, run *store.InviteRun) error`
  - `Health.Invites []PendingInvite`: `struct{ ID, Title, State string; Guests []string; Since time.Time }`, `State` one of `outcome-unknown`, `not-recorded`, `not-told`: what 171's alerts read.
- Rules, by the step found:
  - `prepared`, `created` with no draft: nothing left; the created rows are deleted, the run ends as not sent.
  - an email at `drafted`: its draft is deleted; not sent.
  - an email at `sending` or `unknown`: `mail.Resolve`. Sent: the run goes on, later emails included. Not sent: as §8's row for that email. Unknown within `mail.SendGrace`: later.
  - `told`: `writeInvited`, until it lands or `Ends` passes.
- Switch off (`SetInvites` false, or answers off): a run no email of which left ends as not sent; one with an email out is finished; `NotTold` is cleared.
- A write Proton refuses for good (422), and a run without `Ends` (a series without end), must not block their meeting for ever: `pcb:invitation-in-flight` refuses every other save of it meanwhile.
- A run taken up again leaves out one guest Proton cannot reach any more, instead of giving up their whole group.
- `NotTold` after an edit in Proton's web app: the guests removed there, or told by it, are no longer not told.
- A logout says what it drops of the journal, as it does of `answers.sealed`.

- [ ] **Step 1: Write the failing tests**

```go
func TestInviteRestartAtEachStep(t *testing.T) {
	// for each step and each email of "remove C, add D, move": stop pcb there (the fake's OnRequest
	// cancels Serve), reopen, let the loop run
	// want, every time: no recipient got two emails; if any left, Proton holds the move and the
	// guests told; if none did, Proton is as before the save; the journal ends empty
}
func TestInviteRetriedWriteOverWebEdit(t *testing.T) {
	// told, write failed, the meeting changed in the web app meanwhile: at a lower SEQUENCE, or on a row without guests,
	// the retry writes what guests were told; at the same one or above it writes nothing (P2)
}
func TestInviteSwitchOffFinishesWhatLeft(t *testing.T) { /* the two cases of the rule above */ }
func TestInviteCalendarGone(t *testing.T) { /* the calendar deleted after the email: the run ends, with an activity entry */ }
func TestHealthInvites(t *testing.T) { /* the three states, and none once settled */ }
```

- [ ] **Step 2: Run** `go test ./internal/service -run 'InviteRestart|InviteRetried|InviteSwitch|InviteCalendar|HealthInvites'` — expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/service ./internal/store` — expected: PASS.
- [ ] **Step 5: Commit** `✨ Finish an interrupted invitation without sending it twice`

### Task 9: Documents

**Files:**
- Modify: `spec/SPEC.md` §3 and §9, `spec/mapping.md` §7 and §8, `spec/OPEN.md` (P7), `docs/security.md` (what the emails carry, no session key; the journal), `docs/troubleshooting.md` (the refusals)
- Not yet: `docs/thunderbird.md`, `docs/desktop.md`, `docs/commands.md`, README: with 171, when a person can turn it on; decision 0029 with E24b.

- [ ] **Step 1: Write them.** Each refusal of Global Constraints has one line in `docs/troubleshooting.md`: what it means and what to do.
- [ ] **Step 2: Check** that `grep -rn 'pcb:invit\|pcb:guest\|pcb:too-many' internal/service/writeplan.go docs/troubleshooting.md` names the same codes on both sides.
- [ ] **Step 3: Commit** `📝 Describe inviting guests from calendar apps`, then the gate and pull request 3, which closes https://github.com/Barben360/proton-calendar-bridge/issues/126.

## Spec coverage

| Design | Task |
|---|---|
| §5 switch, needs answers, `SCHEDULE-AGENT` lifted | 2 (CLI: 171) |
| §6 organised, organizer replaced, limit, address, move | 4, 5 |
| §7.2 single meeting; ended meeting; own address; unreachable guests | 4, 5, 6 |
| §7.2 series, occurrences, exceptions | 7 |
| §7.3, §7.4 emails, tokens, key packets | 3b (merged), 1, 6 |
| §8 journal, order, outcomes, not told, in flight, rate | 3, 5, 6, 8 |
| §9 `SCHEDULE-STATUS`, `SCHEDULE-AGENT`, guests' `PARTSTAT` ignored | 4, 6 |
| §9 `X-MOZ-SEND-INVITATIONS:FALSE` ignored | 4 (an `X-MOZ-*` line changes nothing); `docs/thunderbird.md` with 171 |
