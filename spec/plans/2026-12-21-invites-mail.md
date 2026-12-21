# Invites 3b (send invitations, changes and cancellations through Proton) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `internal/proton/mail` sends one iMIP REQUEST or CANCEL to several guests in one email, exactly once, with the same draft-then-send and journal rules as the REPLY.

**Architecture:** The REPLY path stays as it is and becomes the one-recipient case of a general send: a list of addressees, each sealed by its own scheme in one send call (a text package for internal and clear recipients, a MIME package for PGP/MIME ones). A new builder renders the REQUEST and CANCEL (subject, plain-text body, `invite.ics` with its VTIMEZONEs) from the stored VEVENTs. Nothing in `internal/service` changes beyond the REPLY caller's new argument shape: the save that uses this is plan 3c.

**Tech Stack:** Go; go-proton-api (`SendDraftReq.AddTextPackage`, `AddMIMEPackage`, `SendPreferences`); gopenpgp; pcb's `internal/proton/api`, `internal/ical`; the fake Proton `internal/proton/protontest`.

**Spec:** `spec/designs/2026-12-20-invites-design.md` §7.1, §7.3, §14 row 3b; `spec/experiments/raw/2026-12-20-organizer-flows.md`. The REPLY rules it extends: `spec/designs/2026-12-09-invitations-design.md` §6.4, decision 0025.

**Order with the other phase 3 plans:** this plan first. The early live probe E24a (design §13) sends its REQUEST and CANCEL with this plan's code, so it follows this plan and comes before plan 3c.

## Global Constraints

- One email per group; every guest of the group in `To`; one send call; never retried (`api.PostOnce`); a send whose answer is lost is read back (`Resolve`), never sent again (decision 0025).
- Recipient schemes: internal for a Proton address, PGP/MIME for a published key, clear otherwise (`LookupRecipient`); no address book.
- Attachment: `invite.ics`, `text/calendar; method=<REPLY|REQUEST|CANCEL>; charset=utf-8`.
- REQUEST VEVENT properties (design §7.3): `UID`, `DTSTART`, `DTEND`, `DURATION`, `RRULE`, `RDATE`, `EXDATE`, `RECURRENCE-ID`, `SEQUENCE`, `DTSTAMP` (now), `SUMMARY`, `LOCATION`, `DESCRIPTION`, `STATUS`, `URL`, `ORGANIZER`, `ATTENDEE` (with `RSVP=TRUE` and `X-PM-TOKEN`), `X-PM-CONFERENCE-ID`, `X-PM-CONFERENCE-URL`, `X-PM-SHARED-EVENT-ID`, and `X-PM-SESSION-KEY` when given. Nothing else: no VALARM, no `X-MOZ-*`, no other client line [call of this plan, within §7.3: a keep-list, so a client's private lines never reach guests].
- CANCEL VEVENT properties: `UID`, `DTSTART`, `DTEND`, `SEQUENCE`, `RECURRENCE-ID`, `ORGANIZER`, `RRULE`, `LOCATION`, `SUMMARY`, `COMMENT`, `DTSTAMP`, `X-PM-SHARED-EVENT-ID`, and `ATTENDEE` lines as bare `mailto:` values.
- `VCALENDAR`: `METHOD`, `PRODID:-//pcb//proton-calendar-bridge//EN`, `VERSION:2.0`, `CALSCALE:GREGORIAN`, one `VTIMEZONE` per `TZID` used.
- `X-PM-TOKEN` = lowercase hex SHA-1 of UID + lowercased address, as `attendeeToken` computes it today (`internal/service/aliasplan.go`).
- Subjects in English: `Invitation: <summary> (<start>)`, `Updated: …`, `Cancelled: …`, `<start>` as the REPLY writes it (`startText`). The summary on one line (`oneLine`).
- Repository rules: never copy from WebClients (GPL); tests bite, against the fake, never the network; gitmoji commit subjects; no address or ID of the author or counterparties anywhere; gate before the pull request: `make lint test` and `GOOS=windows go vet ./...`.

## Review Focus

1. **The same guest twice** (`Bob@x.org` and `bob@x.org`, or `mailto:` in one and not the other): one recipient, one package, or Proton refuses the send. Test: Task 1 `TestSendRefusesDuplicateRecipients`.
2. **A guest list of 100** (Proton's `RecipientLimit`): one draft, one send, every recipient in a package. Test: Task 1 `TestSendToHundredRecipients`.
3. **A summary or location with a newline, a comma or non-ASCII text**: the subject stays on one line, the ICS keeps the stored escaping byte for byte. Test: Task 4 `TestInviteKeepsEscapingAndOneLineSubject`.
4. **An all-day or floating event, and a series whose exceptions use another zone**: no VTIMEZONE for a date or a floating time, one for each zone used anywhere. Test: Task 4 `TestInviteVTimezonesPerZoneUsed`.
5. **A zone whose rules changed** (America/Sao_Paulo dropped DST in 2019): the VTIMEZONE still gives Go's offsets over the event's span. Test: Task 3 `TestVTimezoneZoneThatChangedRules`.

---

## Pull request (new issue "3b", epic https://github.com/Barben360/proton-calendar-bridge/issues/115): Tasks 1 to 4

### Task 1: Several recipients and the method of the attachment

**Files:**
- Modify: `internal/proton/mail/calls.go` (`CreateDraft`, `AttachICS`, `SendDraft`, `packages`, `icsType`), `internal/proton/mail/send.go` (`Send`), `internal/proton/mail/reply.go` (`Message`, `BuildReply`)
- Modify: `internal/service/answers.go:846` and `internal/lab/probe/rsvp.go` (callers)
- Modify: `internal/proton/protontest/mail.go` (`SentMail` per recipient, the attachment's MIME type)
- Test: `internal/proton/mail/send_test.go`, `internal/proton/mail/calls_test.go`

**Interfaces:**
- Produces:
  - `type Addressee struct { Email, Name string; Recipient Recipient }`
  - `Message` gains `Method string` (`"REPLY"`, `"REQUEST"`, `"CANCEL"`); `BuildReply` sets `"REPLY"`.
  - `func CreateDraft(ctx context.Context, c *api.Client, from gpa.Address, kr *crypto.KeyRing, to []Addressee, m Message) (Draft, error)`
  - `func SendDraft(ctx context.Context, c *api.Client, d Draft, kr *crypto.KeyRing, to []Addressee, m Message) error`
  - `func Send(ctx context.Context, c *api.Client, from gpa.Address, kr *crypto.KeyRing, to []Addressee, m Message, draftID string, j Journal, now func() time.Time) Result`
  - `protontest.SentMail` gains `ICSType string` (the attachment's MIME type) and `Opened map[string]Opened`, `type Opened struct{ Body, ICS string }`, keyed by lowercased recipient: what each recipient decrypts.

- [ ] **Step 1: Write the failing tests**

```go
// One email to an internal, a clear and a PGP/MIME guest: one SentMail,
// To holds the three, and each opens the same body and ICS.
func TestSendToSeveralRecipientsOfEachScheme(t *testing.T) {
	// r := newRig(t); internal, clear and PGP addressees (SetRecipientKey)
	// res := mail.Send(..., []mail.Addressee{in, clear, pgp}, m, "", j, clock)
	// want: res.Outcome == OutcomeSent; len(SentMail()) == 1
	// want: sent.To equals the three addresses in order
	// want: for each: sent.Opened[addr].Body == m.Body && sent.Opened[addr].ICS == string(m.ICS)
	// want: sent.Schemes == {in: InternalScheme, clear: ClearScheme, pgp: PGPMIMEScheme}
}

func TestSendToHundredRecipients(t *testing.T) {
	// 100 clear addressees g000@example.org … g099@example.org
	// want: one SentMail, len(To) == 100, every Opened[addr].ICS == string(m.ICS)
	// want: journal drafted once, sending once
}

func TestSendRefusesDuplicateRecipients(t *testing.T) {
	// to = {bob@example.org, Bob@Example.org}
	// want: OutcomeNotSent, errors.Is(res.Cause, api.ErrNotSent), no draft created (fake holds no draft), SentMail empty
}

func TestSendRefusesNoRecipient(t *testing.T) {
	// to = nil: OutcomeNotSent, errors.Is(res.Cause, api.ErrNotSent), no draft
}

func TestAttachmentTypeFollowsMethod(t *testing.T) {
	// for each method in REPLY, REQUEST, CANCEL: send m with that Method
	// want: SentMail()[i].ICSType == "text/calendar; method=" + method + "; charset=utf-8"
	// and an empty Method is refused before any call (OutcomeNotSent, ErrNotSent, no draft)
}
```

Every existing test in `send_test.go` and `calls_test.go` keeps its assertions, with `to` given as one addressee.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/proton/mail/ -run 'TestSendToSeveral|TestSendToHundred|TestSendRefuses|TestAttachmentTypeFollows'`
Expected: FAIL (compile errors: `mail.Addressee` undefined, `SentMail.Opened` undefined)

- [ ] **Step 3: Implement**

- `CreateDraft` writes every addressee in `ToList` (`Name` as the display name); duplicates (lowercased, `mailto:` stripped) and an empty list are `notSent` before any call.
- `packages` puts internal and clear addressees in one `AddTextPackage` call (its map takes several addresses with their own `SendPreferences`) and PGP/MIME ones in one `AddMIMEPackage` call; `SendDraft` requires the attachment only when a text package exists.
- The attachment's MIME type is built from `m.Method`; an empty or unknown method is `notSent`.
- In the fake, open the packages for every recipient and fill `Opened`; keep `Body` and `ICS` as the first recipient's, so existing tests stay unchanged.

- [ ] **Step 4: Run the package tests and the callers**

Run: `go test ./internal/proton/mail/ ./internal/proton/protontest/ ./internal/service/ ./internal/lab/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/proton/mail internal/proton/protontest/mail.go internal/service/answers.go internal/lab/probe/rsvp.go
git commit -m "✨ Send one calendar email to several recipients"
```

### Task 2: Guests pcb cannot reach

**Files:**
- Modify: `internal/proton/mail/calls.go` (`LookupRecipient`)
- Modify: `internal/proton/protontest/mail.go` (`SetUnreachable`)
- Test: `internal/proton/mail/calls_test.go`

**Interfaces:**
- Produces:
  - `var ErrUnreachable = errors.New("Proton cannot send to this address")`: `LookupRecipient` wraps it when `/core/v4/keys` refuses the address itself: an `*api.Error` with a 4xx status other than 401, 408 and 429. Never on 401, 408, 429, a 5xx or a transport failure.
  - `func (f *Fake) SetUnreachable(email string)`: `/core/v4/keys` answers 422/2001 for it.
- Proton's actual answer for an address that does not exist is unknown: neither go-proton-api nor the WebClients reading names one. The fake's shape is marked unmeasured in `mail.go`'s header. E24a measures it with one lookup of an address that does not exist, and narrows the rule if Proton answers something else.

- [ ] **Step 1: Write the failing tests**

```go
func TestLookupRecipientUnreachable(t *testing.T) {
	// f.SetUnreachable("gone@proton.example")
	// _, err := mail.LookupRecipient(ctx, c, "gone@proton.example")
	// want: errors.Is(err, mail.ErrUnreachable)
}

func TestLookupRecipientTransientIsNotUnreachable(t *testing.T) {
	// fault-inject /core/v4/keys with 502, then 429
	// want: err != nil && !errors.Is(err, mail.ErrUnreachable) for each
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/proton/mail/ -run TestLookupRecipient`
Expected: FAIL (`mail.ErrUnreachable` undefined)

- [ ] **Step 3: Implement** the classification in `LookupRecipient`, and the fake's `SetUnreachable` with the shape note in `mail.go`'s header comment.

- [ ] **Step 4: Run them to verify they pass**

Run: `go test ./internal/proton/mail/ ./internal/proton/protontest/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/proton/mail/calls.go internal/proton/mail/calls_test.go internal/proton/protontest/mail.go
git commit -m "🥅 Tell an unreachable guest from a failed key lookup"
```

### Task 3: VTIMEZONE from a Go zone

**Files:**
- Create: `internal/ical/vtimezone_write.go`
- Test: `internal/ical/vtimezone_write_test.go`

**Interfaces:**
- Produces: `func VTimezone(tzid string, from, to time.Time) (Component, error)`: the VTIMEZONE of the IANA zone `tzid` valid over `[from, to]`. Error for a zone Go cannot load.

- [ ] **Step 1: Write the failing tests**

Each test renders the zone, wraps it in a VCALENDAR, reads it back with the existing `ical.Zone`, and compares offsets with Go's own zone at every hour of the span (`from`, `to` given per case).

```go
func TestVTimezoneMatchesGo(t *testing.T) {
	// cases: Europe/Paris, America/New_York, Australia/Sydney (DST across the year end),
	// Asia/Kolkata (no DST), Pacific/Chatham (offset with minutes); span 2026-01-01 to 2028-12-31
	// want: for every hour h in the span: offset(readBack, h) == offset(goZone, h)
	// want: TZID line == tzid
}

func TestVTimezoneZoneThatChangedRules(t *testing.T) {
	// America/Sao_Paulo over 2018-01-01 to 2020-12-31 (DST dropped in 2019)
	// want: offsets equal Go's at every hour of the span
}

func TestVTimezoneUnknownZone(t *testing.T) {
	// VTimezone("Mars/Olympus", …): want err != nil
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/ical/ -run TestVTimezone`
Expected: FAIL (`ical.VTimezone` undefined)

- [ ] **Step 3: Implement `VTimezone`**

Algorithm (the tests do not fix it):
1. Collect the zone's transitions in `[from − 1 year, to + 1 year]` (scan by day, then bisect to the second).
2. When the transitions of every year in that range fall on the same month, weekday-of-month (or last weekday) and local time for each direction, emit one `STANDARD` and one `DAYLIGHT` observance with `RRULE:FREQ=YEARLY;BYMONTH=m;BYDAY=nSU` (or `-1SU`), as calendar apps write them. A zone without DST gets one `STANDARD` with its offset.
3. Otherwise emit one observance per transition, each with its own `DTSTART` and offsets (no RRULE).
4. Check the result by reading it back with `ical.Zone` over the span. If it disagrees with Go, fall back to step 3's form.

- [ ] **Step 4: Run them to verify they pass**

Run: `go test ./internal/ical/ -run TestVTimezone`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/ical/vtimezone_write.go internal/ical/vtimezone_write_test.go
git commit -m "✨ Write a VTIMEZONE for an IANA zone"
```

### Task 4: Build a REQUEST and a CANCEL

**Files:**
- Create: `internal/proton/mail/invite.go`
- Modify: `internal/service/aliasplan.go` (use the moved token)
- Test: `internal/proton/mail/invite_test.go`

**Interfaces:**
- Consumes: `ical.VTimezone` (Task 3), `Message` with `Method` (Task 1), `startText`, `oneLine` (`reply.go`).
- Produces:

```go
type InviteKind int

const (
	KindInvitation InviteKind = iota + 1 // REQUEST to guests new to the meeting
	KindUpdate                           // REQUEST to guests who stay
	KindCancel                           // CANCEL
)

type Field string // what an update changed, for the body

const (
	FieldTitle       Field = "title"
	FieldTime        Field = "time"
	FieldLocation    Field = "place"
	FieldDescription Field = "description"
)

// Invite is one email of a save. Events is the master then its
// exceptions, or one occurrence (RECURRENCE-ID): their SEQUENCE is
// already what the email must carry (the caller computes it).
type Invite struct {
	Kind          InviteKind
	From, FromName string
	Events        []ical.Component
	Changed       []Field
	SharedEventID string
	SessionKey    []byte // nil: no X-PM-SESSION-KEY
	Comment       string // CANCEL only, optional
	Now           time.Time
}

func BuildInvite(in Invite) (Message, error)

// AttendeeToken is Proton's X-PM-TOKEN of a guest (moved from
// internal/service/aliasplan.go's attendeeToken, same result).
func AttendeeToken(uid, email string) string
```

- [ ] **Step 1: Write the failing tests**

```go
func TestInviteRequestKeepsOnlyListedProperties(t *testing.T) {
	// event with VALARM, X-MOZ-GENERATION, X-APPLE-TRAVEL-ADVISORY, COLOR, plus every listed property
	// m := BuildInvite(KindInvitation …); want m.Method == "REQUEST"
	// want: the decoded VEVENT holds exactly the Global Constraints' REQUEST list present in the input,
	//       no VALARM, no X-MOZ-*, no X-APPLE-*, no COLOR
	// want: DTSTAMP == in.Now in UTC; X-PM-SHARED-EVENT-ID == in.SharedEventID
}

func TestInviteRequestAttendeesHaveRSVPAndToken(t *testing.T) {
	// ATTENDEE;CN=Bob:mailto:bob@example.org without RSVP or token
	// want: RSVP=TRUE, X-PM-TOKEN=AttendeeToken(uid, "bob@example.org"), CN=Bob kept
	// want: an existing X-PM-TOKEN is kept, not recomputed
}

func TestInviteSessionKeyOnlyWhenGiven(t *testing.T) {
	// SessionKey nil: no X-PM-SESSION-KEY; SessionKey {1,2,3}: X-PM-SESSION-KEY:AQID
}

func TestInviteCancelKeepList(t *testing.T) {
	// KindCancel on the same event: Method "CANCEL"
	// want: exactly the CANCEL list's properties present in the input; ATTENDEE values bare
	//       ("mailto:bob@example.org", no parameter); no DESCRIPTION, no STATUS, no X-PM-SESSION-KEY even when given
}

func TestInviteSeriesCarriesExceptions(t *testing.T) {
	// Events = master (RRULE) + two exceptions (RECURRENCE-ID): want three VEVENTs, same UID, master first
	// and Events with two UIDs: want an error
}

func TestInviteVTimezonesPerZoneUsed(t *testing.T) {
	// master DTSTART;TZID=Europe/Paris, exception DTSTART;TZID=America/New_York: two VTIMEZONEs, one per TZID
	// all-day event (VALUE=DATE) and floating event: no VTIMEZONE
}

func TestInviteSubjects(t *testing.T) {
	// Kick-off, DTSTART;TZID=Europe/Paris:20261209T090000
	// want: "Invitation: Kick-off (Wed 9 Dec 2026 09:00 (Europe/Paris))", "Updated: …", "Cancelled: …"
}

func TestInviteBodies(t *testing.T) {
	// invitation: body contains FromName, the summary, the start text, the location and the description
	// update with Changed {FieldTime, FieldLocation}: body names "time" and "place", not "title"
	// cancel of an occurrence (RECURRENCE-ID): body names the occurrence's start
}

func TestInviteKeepsEscapingAndOneLineSubject(t *testing.T) {
	// SUMMARY:Lunch\, then\nreview — café
	// want: subject on one line, "Lunch, then review — café" readable; ICS SUMMARY line byte-identical to the input
}

func TestInviteRefusals(t *testing.T) {
	// no events; no UID; no ORGANIZER; KindInvitation/KindUpdate without ATTENDEE; From empty or with CR/LF;
	// Kind 0: each returns an error
}

func TestAttendeeTokenUnchanged(t *testing.T) {
	// AttendeeToken("uid-1", "Bob@Example.org") == the value aliasplan's attendeeToken gave
	// (hex SHA-1 of "uid-1bob@example.org", written out as a literal in the test)
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/proton/mail/ -run 'TestInvite|TestAttendeeToken'`
Expected: FAIL (`mail.BuildInvite` undefined)

- [ ] **Step 3: Implement `BuildInvite` and `AttendeeToken`**

- Copy properties by keep-list, as `BuildReply` does (`copied`), with one list per method.
- VTIMEZONE span: the earliest `DTSTART` minus a day to the latest `DTSTART` plus a year.
- Body wording is the builder's within design §7.3, in English. The body is plain text, one fact per line, no HTML.
- `internal/service/aliasplan.go` calls `mail.AttendeeToken`; delete its `attendeeToken`.

- [ ] **Step 4: Run the tests and the gate**

Run: `go test ./internal/proton/mail/ ./internal/service/ && make lint test && GOOS=windows go vet ./...`
Expected: PASS, no lint finding

- [ ] **Step 5: Commit**

```bash
git add internal/proton/mail/invite.go internal/proton/mail/invite_test.go internal/service/aliasplan.go
git commit -m "✨ Build invitation, update and cancellation emails"
```

## After this plan

- Open the pull request "✨ Send invitations, changes and cancellations through Proton" against `main`, linking the new 3b issue. No user-facing change, so no docs or screenshots.
- Then E24a (design §13): a `pcb-lab` probe that sends a REQUEST and a CANCEL with this code to both counterparties, writes a meeting with `AddedProtonAttendees`, and calls `busy-schedule`. The author must be present.
- Then the plan for 3c, written with E24a's results.
