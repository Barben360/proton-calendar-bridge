# Invitations, phases 0 and 1: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task by task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the E20 tooling and run E20 (what Proton does with invitations by itself). Show Proton's "add invitations" setting, and serve invitations as invitations: calendar-user-address-set, only alarms editable, the MCP invitation view.

**Architecture:** E20 adds read-only `pcb-lab` probes plus one alarm probe, an experiment page and a HUMAN-CHECKS step played with the author. Phase 1b reads `AutoImportInvite` from `GET /settings/calendar` (already read for the default calendar) with each settings refresh. It carries the value in `service.Health` to the ctl status, the CLI `--json` and the pcb-ui account pane. Phase 1a moves the invitation rule from "has an `AddressKeyPacket`" to "ORGANIZER is not one of the account's addresses". It writes an invitation's alarms through `PUT …/personal`, serves the principal's addresses, and marks invitations in the MCP views.

**Tech Stack:** Go, go-proton-api types, pcb's `internal/proton/api` client, Fyne (pcb-ui), the fake Proton `internal/proton/protontest`, the lab fake `internal/lab/labtest`.

**Spec:** `spec/designs/2026-12-09-invitations-design.md` (§5, §6.1, §7.1, §7.2). Phase 2 gets its own plan from the E20 report.

## Global constraints

- Live Proton calls only against the test account, through `scripts/live/run.sh` in a run root; at most one login per lab run, 60 s between logins, `Retry-After` honoured. The global login budget (14) is spent: each new login needs the author's `--extra-login "<reason>"` (ruling L7).
- Never write a machine name, local path, account address, Proton ID or message ID of the author or of the counterparties into the repository. Counterparties are named "the Proton organizer" and "the external organizer".
- Never copy from ProtonMail/WebClients (GPL-3.0).
- Tests bite: each fails when the behaviour it guards is missing or wrong. The fake Proton, never the network.
- `--json` envelope and exit codes unchanged in shape; new fields are additive.
- pcb gets no button or command that acts on an event (author).
- pcb never changes a Proton setting; pcb-lab may, for the experiment only, and restores it.
- Docs and `make screenshots` output in the same pull request as a UI change.
- Pull requests target `feat/invitations`, gitmoji titles, squash merge; the feature branch merges into `main` at the end (https://github.com/Barben360/proton-calendar-bridge/pull/128).
- Gate before each pull request: `make lint test`, `GOOS=windows go vet ./...`.

## Review focus

1. **An invitation already answered in Proton's web app** (upgraded row: no `AddressKeyPacket`, ORGANIZER someone else). From phase 1, everything but the alarms is refused. Test it in Task 7.
2. **An event the account organises with attendees whose ORGANIZER is a secondary address** of the account (alias). It is not an invitation and stays editable. Test it in Task 7.
3. **An event with no ORGANIZER at all** (the common case: a personal event). It is never an invitation. Test it in Task 7.
4. **`AutoImportInvite` absent from the settings answer** (older API, or a field renamed). It reads `null` / "Unknown", never `false`. Test it in Task 3.
5. **A Thunderbird PUT on an invitation that changes only `DTSTAMP`, `LAST-MODIFIED` and `X-MOZ-*`.** It answers 204 with no Proton call, never 403 (Thunderbird does this on every dismissal). Test it in Task 7.

---

## Pull request A (issue https://github.com/Barben360/proton-calendar-bridge/issues/116): E20 tooling, then the live run

### Task 1: E20 probes

**Files:**
- Create: `internal/lab/probe/invitations.go`, `internal/lab/probe/invitations_test.go`
- Modify: `cmd/pcb-lab/probe.go` (register three commands), `cmd/pcb-lab/main_test.go`

**Interfaces:**
- Produces:
  - `probe.MailAccess(ctx, s *session.Session, rec *record.Recorder) (MailAccessResult, error)`.
    - `MailAccessResult{Scopes []string "scopes"; HasMailScope bool "has_mail_scope"; Messages Access "messages"; MessageFields []string "message_fields"; AttachmentInfo, SenderIsProton bool; CoreEvents Access "core_events"; CoreEventHasMessages bool "core_event_has_messages"; Settings Access "settings"; AutoImportInvite *int "auto_import_invite"}`.
    - Calls:
      - `GET /mail/v4/messages` with `Limit=1`: keeps only the sorted key names of `Messages[0]`, plus whether `AttachmentInfo` and `Sender.IsProton` exist;
      - `GET /core/v4/events/latest`, then `GET /core/v4/events/{EventID}`: whether a `Messages` key exists;
      - `GET /settings/calendar`: `CalendarUserSettings.AutoImportInvite`.
    - Each exchange goes through `save`, redacted; a query goes in `Exchange.Query`, never in the path.
  - `probe.InvitationRows(ctx, s, rec, calID string, since time.Time) ([]RowFacts, error)`. `RowFacts{ID "id"; UID "uid_hash" (first 12 hex of SHA-256 of the UID); CreateTime, ModifyTime int64; IsOrganizer int; HasSharedKeyPacket, HasAddressKeyPacket, HasCalendarKeyPacket, HasAddressID, HasSharedEventID bool; RecurrenceID *int64; Attendees []struct{Status int} "attendee_statuses"; Parts map[string]int "parts"}`. It lists rows with `ModifyTime >= since` through the same event listing pcb's feed uses (`GET /calendar/v1/{cal}/events` with its existing paging query), and counts the card types: `shared_signed`, `shared_encrypted`, `calendar_signed`, `calendar_encrypted`, `personal`.
  - `probe.InvitationAlarm(ctx, s, rec, calID, eventID string, minutes int) (Answer, error)`: `PUT /calendar/v1/{cal}/events/{id}/personal` with body `{"Notifications":[{"Type":1,"Trigger":"-PT<minutes>M"}],"Color":null}` through `s.API`, `PutOnce`.
  - Commands:
    - `pcb-lab probe mail-access`;
    - `pcb-lab probe invitation-rows --calendar ID --since RFC3339`;
    - `pcb-lab probe invitation-alarm --calendar ID --event ID --minutes N --yes` (refused without `--yes`: it writes).
  - All three need `--state-dir` (`explicitDir`) and take `--record-dir`.

- [ ] **Step 1: Write the failing tests.** In `invitations_test.go`, against `labtest.NewFront`:
  - `TestMailAccessReportsFieldsNotValues`: the reply has `Messages[0]` with `Subject:"secret subject"`, `AttachmentInfo:{...}` and `Sender:{Address:"x@y", IsProton:1}`. Assert that `AttachmentInfo` and `SenderIsProton` are true and that `MessageFields` contains `"Subject"`. Assert that no recorded file under `rec.Dir` contains `secret subject` or `x@y`.
  - `TestMailAccessInsufficientScope`: the messages reply is 403, code 9101. Assert `Messages.Code == 9101` with no error (a measurement, not a failure), and `HasMailScope` false when `s.Scopes` lacks `mail`.
  - `TestMailAccessAutoImportInvite`: the settings reply has `AutoImportInvite:1`, so assert `*AutoImportInvite == 1`. With the key absent, assert it is nil.
  - `TestInvitationRowsFacts`: two rows, one with `AddressKeyPacket` and `AddressID` set and one with `SharedKeyPacket`. Assert the `Has*` booleans, the attendee statuses, the part counts, and that `UID` is a 12-character hex hash, not the UID.
  - `TestInvitationAlarmBody`: assert the front logged `PUT /calendar/v1/c1/events/e1/personal` with the exact body above for `minutes=15`.
  - In `cmd/pcb-lab/main_test.go`: `invitation-alarm` without `--yes` exits 2 and makes no request.
- [ ] **Step 2: Run them.** Run `go test ./internal/lab/probe/ ./cmd/pcb-lab/ -run 'MailAccess|InvitationRows|InvitationAlarm'`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** the three functions and commands as specified. Each command's text output is one line per measurement; `--json` gives the result struct.
- [ ] **Step 4: Run the tests again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `🧪 Add pcb-lab probes for the invitations experiment (E20)`.

### Task 2: E20 page and the author's script

**Files:**
- Create: `spec/experiments/E20-invitations-live.md`
- Modify: `spec/HUMAN-CHECKS.md` (new step 15), `spec/experiments/DATASET.md` (the counterparties, unnamed), and `spec/designs/2026-12-09-invitations-design.md`:
  - §5 step 1: already answered at login;
  - §5 step 7: moved to phase 2a's live check;
  - §6.1: the settings endpoint is `GET /settings/calendar`, read with the 10-minute settings refresh.

- [ ] **Step 1: Write the E20 page.** Use E03's shape: Question, Current conclusion, Method, Results, Feeds. Record the existing evidence for step 1: the `Other` lab session of 2026-11-12 (HUMAN-CHECKS step 2a) was granted the `mail` scope at login, and so was `web-calendar` (2c); `external-drive-caloxide` (2d) was not. `probe mail-access` checks that the endpoints answer. List steps 2 to 6 and 8 to 10 as design §5 has them, each with the probe or the author action that measures it. Step 5's PGP case is "not measurable with these counterparties" (Gmail cannot send PGP). Step 9 (`Overwrite:1`) is a source reading only.
- [ ] **Step 2: Write HUMAN-CHECKS step 15.** It is one author sitting, in the order below, each action timed in UTC:
  - the agent's `probe invitation-rows` after each action;
  - pcb's own view through `pcb sync` and a CalDAV `calendar-multiget` on the rows found.

  Author actions:
  - 15.1 From the external organizer's calendar: a new event inviting the test account, its time changed, a weekly series with one occurrence moved, then the first event cancelled.
  - 15.2 The same from the Proton organizer's web app.
  - 15.3 In the test account's Proton web app, Settings only, never the inbox: turn "Add to calendar and mark as pending" off. The external organizer sends a new invitation and updates it. Then turn the setting back on.
  - 15.4 Put the external organizer's address on the test account's spam list (Settings, Filters). The external organizer sends an invitation. Then remove the address from the list.
  - 15.5 The test account organises an event in its web app with both counterparties invited. Each counterparty accepts in its own app.
  - 15.6 The test account answers the Proton organizer's invitation in its web app. The author watches the Proton organizer's inbox for a reply email.
  - 15.7 The agent runs `probe invitation-alarm` on a 15.1 row, then the external organizer changes that event again.

  Logins: one `pcb` login and one `pcb-lab` login, 60 s apart, each with the author's `--extra-login` reason. The counterparties' addresses come only from `~/.config/pcb-live/` (a local `invitations.env`, never committed); the step names the variables, never values.
- [ ] **Step 3: Check and commit.** Grep the diff for `@` and long hex runs; none may be an address or ID. Message: `📝 Write the invitations experiment E20 and its live step`.

### Task 3 (live, needs the author): run E20 and write its results

- [ ] Run HUMAN-CHECKS step 15. Fill E20's Results with the facts per step, redacted. Commit the recordings under `spec/experiments/raw/E20/`, after checking each by eye. Open one issue per wrong rendering found, linked from https://github.com/Barben360/proton-calendar-bridge/issues/117.
- [ ] Gate (design §5): report the two stop conditions to the author before phase 2 starts.
- [ ] Commit `🧪 Record what Proton does with invitations by itself (E20)`. Open pull request A into `feat/invitations`.

Tasks 1 and 2 can be merged as pull request A's first part, before the live run: the live results then go into a second pull request for the same issue.

## Pull request B (issue https://github.com/Barben360/proton-calendar-bridge/issues/118): Proton's "add invitations" setting

### Task 4: read the setting and carry it to the status

**Files:**
- Modify: `internal/proton/calendar/list.go` (`UserSettings`, with `DefaultID` kept as a wrapper), `internal/proton/protontest/calendars.go` (serve `AutoImportInvite`, add the setter), `internal/service/health.go`, `internal/service/serve.go` (`refreshSettings`), `internal/service/objects.go` (`loadKeys`), `internal/cli/account.go`
- Test: `internal/proton/calendar/list_test.go`, `internal/service/health_test.go` (or the serve tests that already drive `refreshSettings`), `internal/cli/account_test.go`

**Interfaces:**
- Produces:
  - `calendar.UserSettings(ctx, c *api.Client) (Settings, error)`, where `Settings{DefaultCalendarID string; AutoImportInvite *bool}` (nil when the key is absent; `true` for any non-zero number).
  - `protontest.(*Fake).SetAutoImportInvite(v *int)` (nil: the key is left out).
  - `service.Health.ProtonAddsInvitations *bool "proton_adds_invitations,omitempty"`, set at the key load and at each settings refresh. On a failed read it keeps the last value.
  - `cli.accountEntry.ProtonAddsInvitations *bool "proton_adds_invitations"` (always present: `null` when unknown), taken from the account's `Health`.

- [ ] **Step 1: Write the failing tests.**
  - `TestUserSettingsAutoImportInvite`, table-driven on the fake: `1 → true`, `0 → false`, absent → nil, and DefaultCalendarID unchanged.
  - `TestHealthCarriesProtonAddsInvitations`: Serve against the fake with `SetAutoImportInvite(&0)`. After the first pass, `Health().ProtonAddsInvitations` points to false. Set `&1`, advance the clock past `settingsRefresh`, run another pass: it is true. Make the next read fail with 503: it stays true.
  - `TestAccountListJSONProtonAddsInvitations`: `--json` carries `"proton_adds_invitations": true` from the status, and `null` when Health has none.
- [ ] **Step 2: Run them.** Expected: FAIL.
- [ ] **Step 3: Implement.** `refreshSettings` and `loadKeys` call `UserSettings` once each time they read the bootstraps. A failed read logs at debug and keeps the value: it never fails the refresh.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Read Proton's "add invitations to the calendar" setting`.

### Task 5: pcb-ui Invitations block

**Files:**
- Modify: `internal/ui/model.go` (`AccountView.ProtonAddsInvitations *bool`, filled in `accountView` from `as.Health`), `internal/ui/desktop/account.go` (block between `adapters` and `p.conn`), `internal/ui/desktop/screenshots_test.go` (alice: true), `docs/desktop.md`, `docs/commands.md` (the `--json` field), `docs/assets/ui/*` (from `make screenshots`)
- Test: `internal/ui/desktop/account_test.go` (or the existing pane tests)

**Interfaces:**
- Consumes: `service.Health.ProtonAddsInvitations` (Task 4).
- Produces: `accountPane.invites *fyne.Container`, a group titled `INVITATIONS` with one row:
  - key: "Proton adds invitations to your calendar";
  - value: `badge` `On (Proton)`, `Off (Proton)` or `Unknown`;
  - sub-line: a caption `wrapped` label, as `agentHint`.

  Copy, exact (design §7.1, §7.2):
  - true: "Proton's own setting: invitations and their updates reach your calendar without you opening the email. Change it in Proton Mail's settings."
  - false: "Invitations reach your calendar only once you answer them in Proton Mail."
  - unknown: "Proton's own setting, read at the next sync."

  The block is hidden while the account is not ready (same rule as `p.conn`'s data).

- [ ] **Step 1: Write the failing test.** `TestInvitationsRowStates`: `setAccount` with nil, true and false. Assert the badge text and the sub-line text exactly, and that no button or check exists in the block (walk `p.invites`'s objects and assert none is a `*widget.Button` or `*widget.Check`).
- [ ] **Step 2: Run it.** Expected: FAIL.
- [ ] **Step 3: Implement** the block, using the `group`, `groupRow`, `badge` and `wrapped` helpers.
- [ ] **Step 4: Check.** The test passes. Run `make screenshots`, then look at `docs/assets/ui/account-light.png` and `account-dark.png` by eye. Update `docs/desktop.md` and `docs/commands.md`. Run `make lint test`.
- [ ] **Step 5: Commit.** Message: `💄 Show Proton's invitation setting in the account pane`. Open pull request B into `feat/invitations`.

## Pull request C (issue https://github.com/Barben360/proton-calendar-bridge/issues/117): serve invitations as invitations

Task 7 writes alarms through `PUT …/personal`. Its live confirmation is E20 step 15.7. If E20 contradicts the fake's shape, fix the fake and the code before merging C.

### Task 6: calendar-user-address-set

**Files:**
- Modify: `internal/service/api.go` (interface), `internal/service/render.go` or `agenda.go` (`Local.Addresses`), `internal/service/hub_api.go` (routing), every test double of `service.API` (compiler-led), `internal/caldav/propfind.go`, `internal/caldav/xml.go` (multi-href)
- Test: `internal/caldav/contract_test.go` (or `report_test.go`), `internal/service/agenda_test.go`

**Interfaces:**
- Produces:
  - `service.API.Addresses(ctx) ([]string, error)`: the account's enabled addresses, by `Order` (primary first), lower-cased as Proton gives them, with no network call. It returns `ErrWaitingForLogin` before keys load.
  - `(*resource).addHrefs(name xml.Name, hrefs []string)`.
  - The principal gets `C:calendar-user-address-set` with `mailto:` hrefs.

- [ ] **Step 1: Write the failing tests.**
  - `TestPrincipalCalendarUserAddressSet`: a PROPFIND on the principal for that property returns two `<D:href>` elements, `mailto:primary@…` first, then `mailto:alias@…`. An `allprop` does not list it (hidden as `supported-report-set` is).
  - `TestAddressesOrder`: two fake addresses whose `Order` is the reverse of their creation order, plus one disabled address. The result is ordered by `Order` and leaves out the disabled one.
- [ ] **Step 2: Run them.** Expected: FAIL.
- [ ] **Step 3: Implement.** The source is `ks.u.Addresses`. Before the keys load, the principal answers the property 404 in the propstat (as for an unknown property), not 500.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Commit.** Message: `✨ Serve the account's addresses on the CalDAV principal`.

### Task 7: an invitation is an organizer that is not ours; only alarms change

**Files:**
- Create: `internal/proton/events/personal.go`, `internal/proton/events/personal_test.go`
- Modify:
  - `internal/service/writeplan.go`: `invitation` from the ORGANIZER and the account's addresses; the plan's alarm-only path; `PlanDelete`;
  - `internal/service/write.go`: execute an alarm-only plan with `PutPersonal` instead of `Sync`; read back; patch the cache;
  - `internal/proton/protontest/events.go`: the `PUT …/personal` route, which stores `Notifications` on the row and bumps `ModifyTime`;
  - `spec/mapping.md` §8;
  - `docs/thunderbird.md` (invitations: only alarms change; `X-MOZ-LASTACK` not kept);
  - `spec/OPEN.md` (`X-MOZ-LASTACK`).
- Test: `internal/service/writeplan_test.go`, `internal/service/write_test.go`, `internal/caldav/write_test.go`

**Interfaces:**
- Produces:
  - `events.PutPersonal(ctx, c *api.Client, calID, eventID string, n NotificationList) error`: `PutOnce` with `{"Notifications": n, "Color": null}`, where `NotificationList` is the type `events.Body` already uses. An empty list sends `[]`: no alarm, not the calendar default.
  - `WritePlan.Personal *PersonalWrite`, with `PersonalWrite{CalendarID, EventID string; Notifications events.NotificationList}`. When it is set, `Ops` is empty.
  - `Defaults.Own func(email string) bool`: the account's addresses, from `ownAddresses()`.
- Rule (design §6.1): an invitation is any event whose master's ORGANIZER email is set and is not `Own`.
  - An invitation PUT that differs from the stored event only in VALARMs gives a `Personal` plan.
  - One that differs only in `DTSTAMP`, `LAST-MODIFIED`, `SEQUENCE`-free `X-MOZ-*` lines, ATTENDEE parameters other than the account's own PARTSTAT, or nothing at all gives an empty plan: 204, no call.
  - A change of the account's own PARTSTAT is ignored while phase 2's switch does not exist (the PUT answers 204, nothing is written, as today).
  - Anything else is `RefuseInvitation`, with reason "only the alarms of an invitation can change".
  - `PlanDelete` on an invitation is `RefuseInvitation` (unchanged), whatever its key packets.
  - `RefusePersonalPart` does not apply to the `Personal` path.
- Comparison: reuse the planner's existing stored-versus-incoming comparison, with the ignored properties listed in one place (`invitationNoise`, a set of property names plus the `X-MOZ-` prefix).

- [ ] **Step 1: Write the failing tests.**
  - `TestPutPersonalBody`, on the fake: a row with one alarm. `PutPersonal` with an empty list leaves the row's `Notifications` `[]`; with `-PT10M` it is that one entry. Assert that the fake received `Color: null` and no `SharedEventContent`.
  - In `writeplan_test.go`, one test per rule above:
    - `TestInvitationAlarmOnlyPlansPersonal` (an upgraded row, no `AddressKeyPacket`, ORGANIZER external: `Personal` set, `Ops` empty);
    - `TestInvitationNoiseIsNoop` (DTSTAMP, LAST-MODIFIED, X-MOZ-GENERATION, X-MOZ-LASTACK changed: empty plan);
    - `TestInvitationSummaryChangeRefused` (`RefuseInvitation`, exact reason);
    - `TestInvitationOwnPartstatIgnored`;
    - `TestOwnAliasOrganizerNotInvitation` (ORGANIZER is a secondary address of the account: a normal plan);
    - `TestNoOrganizerNotInvitation`;
    - `TestInvitationDeleteRefused` (an upgraded row).
  - `TestCalDAVInvitationAlarmPut`, in `caldav/write_test.go`, end to end on the fake: Thunderbird's real PUT shape (a fixture under `internal/caldav/testdata/`, alarm added, X-MOZ lines bumped). It answers 204 (or 201 per the existing write rules). The fake row's `Notifications` change, and the next GET's ETag changes.
- [ ] **Step 2: Run them.** Expected: FAIL.
- [ ] **Step 3: Implement** the plan path, the executor branch and the fake route.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`.
- [ ] **Step 5: Docs and commit.** Update `spec/mapping.md` §8, `docs/thunderbird.md` and `spec/OPEN.md`. Message: `✨ Treat any event organised by someone else as an invitation; only its alarms change`.

### Task 8: MCP invitation view and filter

**Files:**
- Modify: `internal/service/agenda.go` (`AgendaOccurrence.Invitation`, `EventDetail.Invitation`, `OccurrencesRequest.Invitations`), `internal/mcp/tools_read.go`, `docs/agents.md`
- Test: `internal/service/agenda_test.go`, `internal/mcp/tools_read_test.go`

**Interfaces:**
- Produces:
  - `service.InvitationInfo{Organizer string "organizer"; Answer string "answer"}`. `Answer` is one of `needs-action`, `accepted`, `tentative`, `declined`: the PARTSTAT of the ATTENDEE whose email is `Own`, `needs-action` when there is none.
  - `AgendaOccurrence.Invitation *InvitationInfo`, which replaces nothing: `ExternalOrganizer` stays, for compatibility.
  - `OccurrencesRequest.Invitations string`: `""` (all events), `"all"` (invitations only), `"unanswered"` (invitations with answer `needs-action`).
  - MCP `events_list` gets the argument `invitations` (enum `all`, `unanswered`), documented in its schema. `occurrenceView.Invitation` and `eventOut.Invitation` carry `invitation: {organizer, answer}`, under `untrusted`: the organizer address is third-party text.
  - `componentView.Busy` and MCP `free_busy`: an occurrence the account declined, or a `STATUS:CANCELLED` one, is free. Check both are already true; if either is not, fix it.

- [ ] **Step 1: Write the failing tests.**
  - `TestOccurrencesInvitationFilter`: three events (own, invitation pending, invitation accepted). `"unanswered"` returns only the pending one; `"all"` returns two; `""` returns three.
  - `TestEventsListInvitationView`: the MCP JSON for the pending invitation has `untrusted.invitation.organizer` and `invitation.answer == "needs-action"`.
  - `TestFreeBusyCancelledInvitationFree`: a cancelled invitation leaves its slot free.
- [ ] **Step 2: Run them.** Expected: FAIL.
- [ ] **Step 3: Implement** using the existing `own` predicate and `ical.EventData.Attendees`.
- [ ] **Step 4: Run them again.** Expected: PASS. Then run `make lint test`, and update `docs/agents.md`.
- [ ] **Step 5: Commit.** Message: `✨ Show invitations and the account's answer to agents`. Open pull request C into `feat/invitations`.

## After this plan

- Phase 2's plan (issues https://github.com/Barben360/proton-calendar-bridge/issues/119 to https://github.com/Barben360/proton-calendar-bridge/issues/124) is written from the E20 report, once the author has passed the gate.
- Phase 3 starts with its own design (https://github.com/Barben360/proton-calendar-bridge/issues/125).
