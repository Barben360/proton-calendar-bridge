# Trusted members of a shared calendar — design

- **Date**: 2026-12-30
- **Issue**: https://github.com/Barben360/proton-calendar-bridge/issues/188
- **Status**: implemented 2026-12-30 (this change); direction settled with the author 2026-12-30 (option A first, option B as a follow-up, the reporter tests from the branch)
- **Amends (done in this change)**: SPEC §3, §4.1, §5.3, §7.1, §8.4, §13, §15 (group checks, read-back, the session-key proof's meaning, the layout, the selector and route lists), `spec/mapping.md` §8 (the `pcb:not-ours` refusal and `X-PCB-INTEGRITY`), `spec/OPEN.md` (the parked "verify the parts authored by addresses that are not ours" item), `docs/` (a user page, `docs/commands.md`, `docs/desktop.md`, `docs/status.md`, `docs/security.md`, the README)
- **Drive-by, separate commit**: `store.UnsupportedError` gains the store's path so a newer or foreign-sealed `trusted.sealed` (and, pre-existing, `answers.sealed` & co.) names itself in the message shown to the user, instead of always saying "secrets.sealed".

Marks: **[author]** decided by the author; **[call]** the agent's call, open to correction; **[source]** read in the code or in Proton's clients, not measured; **[to check]** a live check on an edit share, which needs the reporter's account (§8).

## 1. Why

In a calendar shared with edit rights, pcb refuses to edit an event another member wrote (`pcb:not-ours`), while Proton's web app allows it. In a family calendar that is a large part of the events (issue #188).

The refusal is deliberate (rulings M4-R18, M4-R19): a write re-seals every part of the row with the account's own signing key (`cards.Seal` signs each part, `internal/proton/cards/seal.go`), so pcb must be able to verify what it re-signs. Today it holds verification keys only for the account's own addresses (`keyState.own`, `internal/service/render.go`; `GroupKeys.Own`, `internal/service/write.go`), so a part authored by another member is never verified and any write to it is refused before planning (`resignable`, `internal/service/writeplan.go`).

This was parked in `spec/OPEN.md` as "later, with E10 and a public-key lookup": verify the parts authored by addresses that are not ours; until then they never mark an event `X-PCB-INTEGRITY:unverified` (M3-R36) and an edit of such an event is refused, on an edit share too.

## 2. Goals and limits

Goals (this pull request, **option A** of the issue discussion) [author]:
- The user declares **trusted members** of a shared calendar and gives pcb their **public keys**. Before re-signing an event, pcb verifies every part authored by a trusted member with that member's key.
- **Off by default**: with no trusted member configured, behaviour is byte-for-byte today's.
- A part that is **unsigned**, whose signature **does not verify**, or authored by an address that is **neither the account's nor a trusted member's**, is still refused.
- The trade-off is accepted [author]: after an edit, the rewritten parts carry the **editor's** signature, not the original author's — what Proton's web app does too.
- Managed from the CLI (`pcb trust add|list|remove`), the control API, and `pcb-ui`; documented for users.

Follow-up, **not** in this pull request (**option B**) [author]: fetch a member's public key from Proton on first sight, show the fingerprint for confirmation, pin it. The verification stays offline, as here.

Not in scope [call]:
- A separate on/off switch: the trusted list being empty **is** off. Removing every member turns the feature off.
- Verifying parts of authors that are neither own nor trusted: they still never mark and still refuse writes (M3-R36 stands for them).
- Invitation handling: invitations keep their own path (alarms through `PUT …/personal`, answers); `Defaults.Own` and `invitedBy` are untouched, so a trusted member's address never counts as the account's for invitations, SCHEDULE-AGENT, answers or aliases.
- Editing events in calendars shared **view-only**: the write gate (`calendar.Access.Gate`) still refuses those.

Anti-goals:
- pcb signing with a trusted member's key: trusted keys are **public only**, held outside `AddrKRs` and `Signer`, and refused at add time and at load time if they carry private material.
- Silently trusting a key the user did not confirm: the email-to-key binding is the whole security of the feature; the CLI shows the fingerprint and the docs say how to check it.
- A write reported successful when the rows read back do not hold what was sent (M4-R32 stands).

## 3. Facts this rests on

As the code stood before this change; §4 to §8 record what changed.

- `cards.Open` (`internal/proton/cards/cards.go`) sets `Part.Own` from `own(author)` (our address keyrings only) and computes `Part.Verified` only `if p.Signed && p.Own`, with `verify` (`verify.go`): a detached signature over the exact plaintext bytes, time not checked.
- `checkGroup` → `resignable` (`internal/service/writeplan.go`) refuses `!p.Own` (`pcb:not-ours`) and `!p.Signed || !p.Verified` (`pcb:unverified`), for every part of every row, invitations excepted.
- An update re-seals **all** parts of the row with `Defaults.Signer` (the primary key of the calendar's address, `calendar.Access.Signer`), reusing the row's session keys (`planner.reseal`).
- The read-back `partsHold` (`internal/service/write.go`, M4-R32) answers success only when every part of the rows read back is ours and verifies, and its plaintext is the one sent.
- The render's `unverifiedParts` (`internal/service/render.go`, M3-R36) marks only parts of ours; a part authored by an address not ours never marks: "v1 has no key to check it with".
- The write gate opened on the reporter's edit share (they reached planning, which runs only under `GateOpen`), so the member-passphrase signature verified with our address key there; E10 research G notes other clients see that check fail on calendars shared by another member — to re-check on each share [to check].
- Per-account sealed stores are the pattern for account data (`answers.sealed`, `aliases.sealed`, `invites.sealed`, `internal/store/sealedfile.go`); `state.json` is unsealed and strict, and `config.toml` is global, not per account.
- The fake Proton (`internal/proton/protontest`) verifies every signature with the member's address key and refuses another address's (2001); edit shares have never run live (OPEN.md, issue #99).

## 4. Store

A per-account sealed store **`trusted.sealed`** (`internal/store/trusted.go`, after `sealedFile[T]`), envelope version 1:

```go
type TrustedMember struct {
    Email       string    // canonical, lower case
    Key         string    // armored public key, as given
    Fingerprint string    // the key's fingerprint, shown at add and list
    Added       time.Time
}
type TrustedList struct { Members []TrustedMember }
```

- `NewTrusted(stateDir, sealer)`, `Load`, `Update`; an empty list removes the file. **No `Wipe` on logout** [call, settled after review 2026-12-30]: the list is the user's configuration, as clients.json is — a logout (token expiry, a relogin) must not silently drop it. answers.sealed is wiped because in-flight answers must not resume after a logout (exactly-once email); a static trust list has no such rule. The service's `Logout` therefore does not touch trusted.sealed; removing the account deletes the whole directory with it.
- Add refuses: a malformed email, a key that does not parse, a key **with private material**, a file holding several keys (gopenpgp reads the first armor block only, so the blocks are counted), and re-adding the same email **replaces its key in place**, keeping one entry per email [call, settled: the CLI, the docs and the UI all say so].
- Public keys are not secrets, but the store is sealed like the others: the binding email↔key is security-critical and must not be edited by another local process unnoticed [call].

## 5. Verification (cards)

`cards.Open` takes a second lookup, `trusted func(email string) *crypto.KeyRing` (nil: none), beside `own`:

- `Part.Trusted` (new): the author is a declared trusted member (we hold their key), signed or not.
- `Part.Verified`: the part is signed and verifies with the key held **for its author** — own or trusted. (Today: own only.)
- `Part.Own` is unchanged: the author is one of the account's addresses.

Verification order per part: own keyring first, then the trusted one; a part verifies with at most one of them (the author has one address). A trusted keyring holds public keys only; `verify` needs nothing else.

## 6. Write path

- `resignable` (`writeplan.go`): refuse when `!(p.Own || p.Trusted)` (`pcb:not-ours`); refuse when `!p.Signed || !p.Verified` (`pcb:unverified`). With an empty trusted list this is today's behaviour exactly.
- `partsHold` (read-back, M4-R32): a part passes when `(p.Own || p.Trusted) && p.Verified` and its plaintext is the one sent. **Open question** [to check]: after pcb re-signs a trusted member's part with the editor's key, which `Author` does Proton stamp on the row read back? If it keeps the original author, the part verifies against the trusted key and fails (we signed it, not them); the read-back then needs to accept a part signed by *any* key we hold, or Proton rewrites `Author` to the editor and nothing changes. The reporter's test from the branch settles it; until then the read-back keeps the author-keyed check and a mismatch answers failure, never success.
- Sealing is unchanged: `Defaults.Signer` stays the account's own key; trusted keyrings never reach `SealKeys`.
- **Session-key proof, deliberately widened** [call, flagged for review]: `Event.SessionKeys` (M4-R14, M4-R19) reuses a row's session keys on an update only when every encrypted part under them is `Verified` — today that means verified with an *own* key. With `Verified` extended to trusted keys (§5), the proof means "verified with a key held for the author — ours or a trusted member's". The widening is inherent to the feature: Proton refuses new key packets on an update (live 2026-11-13), so pcb must reuse the row's keys, and on a share those rows were authored by the other member. The primary defence, key-packet pinning (M4-R17), is unchanged; the calendar key itself stays anchored in the member-passphrase signature the write gate verifies with our own address key (R17). SPEC §5.3's residual risks must record this widening when built. **Consumers the widening reaches** [call, recorded after review 2026-12-30]: the write planner's `reseal` (the intended one), and the invites path — `planner.protonGuests` wrapping the row's shared key to newly added guests and `PlanDeleteTelling` emailing guests of a deleted meeting — which now also pass on trusted-proven rows. Same risk class, accepted; the organiser and write-gate checks still apply. Restricting the proof per consumer would need a second SessionKeys variant; not done in v1, flagged for the author's review. **Consumer audit** (final review 2026-12-30): `Event.SessionKeys` has exactly two service callers, `planner.reseal` and `planner.protonGuests`, both listed above. The invitation-answer upgrade (`Local.upgradeInvitation`, answers.go) rewraps the row's `AddressKeyPacket` with `cards.Rewrap` under the invited address's own key and never calls `SessionKeys`, so it does not inherit the widening. `PlanDeleteTelling` inherits it through `resignable` on the group's part flags — its group is built trusted-aware by `OpenGroup` (writeplan.go) — not through `SessionKeys`; its `checkGroup` own-predicate stays own-only, so invitation detection is unchanged.

## 7. Read path

- `unverifiedParts` (`render.go`): a part by a **trusted** member now marks like one of ours (signed and failing, or an unsigned shared/calendar part); a part by an unknown author still never marks. This closes, for trusted members, the M3-R36 gap parked in OPEN.md. `X-PCB-INTEGRITY:unverified` and the `unverified` render counter gain these cases; SPEC §5.3 and mapping.md §8 are updated.
- Trusted keys load with the account's keys into `keyState.trusted` (`newKeyState`), are served through `GroupKeys.Trusted` (`withKeys`), and reach `cards.Open` through `OpenGroup`/`openRow` and the render's row opening. Changes to the list take effect when a **fresh key state** is built — sign-in, relogin, restart — exactly as an address-key rotation does (the periodic refresh reads calendar bootstraps only, OPEN.md); the CLI says so [call, corrected after review 2026-12-30: an earlier draft said "the periodic refresh" too].
- **The list is a render input** [call, added after review 2026-12-30]: the integrity mark depends on it, so `newCalKeys` folds the loaded keys' tags (email:fingerprint, sorted) into the calendar settings — which feed the object ETag, the settings hash and the sync-token generation — under `json:",omitempty"`: byte-identical settings while the list is empty (an upgrade makes no client re-read its calendars, the contract `TestInvitesViewLeavesTheOthersUnchanged` guards), changed ETags once a fresh key state has loaded the changed list — the next sign-in, as above, not the moment the list file changes. `renderVersion` stays 2: the change is conditional on configuration, not universal.

## 8. Surface and live checks

- CLI: `pcb trust add <email> --key-file <path>` (prints the fingerprint; refuses private keys), `pcb trust list`, `pcb trust remove <email>`; `--json` envelopes and the exit codes of `internal/exitcode`, per-account selector as the other account commands.
- Control API: `/v2/accounts/{id}/trust` GET (list) and POST (add), `/v2/accounts/{id}/trust/remove` POST (remove; DELETE bodies being awkward, after the all-POST route table), after the answers routes (`internal/ctl/server.go`, `internal/ctl/client.go`, hub handlers in `internal/service`).
- `pcb-ui`: a trusted-members section on the account pane, built: the list with each member's fingerprint in full (grouped in fours, wrapped, foreground, with Copy) and a Remove button; an add form (email + key-file path) whose confirmation repeats the fingerprint to check with the member, as `pcb trust add` prints it; the hint that changes take effect at the next sign-in. The group shows signed out too (the list is local configuration, as the CLI manages it offline), says "No trusted members." only on a list read empty, and says the list cannot be read rather than showing none; switching accounts clears the form, and an add in flight does not clear the form of the account shown when it returns. Fresh screenshots (`make screenshots`). Parked minor: the per-row Remove buttons sit outside the pane's busy set, so a click during another call is dropped silently (`w.run` ignores a second call); the calls are local sealed-store operations of milliseconds.
- Fake: an edit-share calendar (Write bit) with an event whose parts a second member authored and signed, and that member's public key available to tests (`internal/proton/protontest`, `cmd/pcb-fake/seed.go`).
- Live checks for the reporter [to check]: (1) Proton accepts the update on an edit share, all parts signed by the editor's key; (2) the `Author` the read-back sees; (3) the web app opens the edited event; (4) the member-passphrase gate on their share.

## 9. Tests

- Store (`internal/store/trusted_test.go`, delivered): round-trip sealed (plaintext scan, mode 0600), empty list removes the file, a failed update writes nothing (fn error and unopenable file, `seal.ErrNoKey`), corrupt file refused, another store's file refused both ways (the aad names the store), another sealer refused (`UnsupportedError`), newer version refused without overwrite and its `Explain` names trusted.sealed. Private-key refusal and duplicate handling are add-time validation and are tested with the service layer (§5 surface), not the store.
- Cards: a part by a trusted author verifies with the trusted key; unsigned or bad-signature trusted parts do not; own parts unchanged; unknown authors unchanged; own wins over trusted (`internal/proton/cards/cards_test.go`, `TestOpenVerifiesTrustedMembers`).
- Planner: the `foreign` seed axis of `writeplan_test.go` gains trusted cases — a foreign part refuses with no trusted member, passes with one, still refuses unsigned/unverified; `partsHold` cases in `write_test.go`/`write_keys_test.go`.
- Render: `unverifiedParts` marks a trusted member's bad signature (`render_test.go`).
- CLI/CTL/hub: route and command tests after `internal/ctl/server_test.go`, `cmd/pcb/main_test.go`.
- UI (`internal/ui`, `internal/ui/desktop`): the view carries the list, nil when unreadable (`TestViewCarriesTheTrustedMembers`); the actions go through the hub, refusals included (`TestTrustActionsGoThroughTheHub`, the `refused` table); the pane draws the list, both placeholders, the grouped fingerprint and its Copy, guards the rows across redraws, and pins the form's account behavior (`TestTrustedMembersDrawn`, `TestTrustAddCallsTheBridge`, `TestTrustRemoveCallsTheBridge`, `TestTrustAddFormFollowsTheAccount`, `TestTrustAddBusyDisablesTheForm`, `TestGroupedFingerprint`).
- Fake: an end-to-end edit of a second member's event on an edit share (`make rehearse` scenario).
