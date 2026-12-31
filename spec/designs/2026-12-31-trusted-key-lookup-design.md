# Fetching a trusted member's key from Proton — design (option B)

- **Date**: 2026-12-31
- **Issue**: https://github.com/Barben360/proton-calendar-bridge/issues/190 (follow-up of #188, step 1 shipped in #189)
- **Status**: in implementation on `feat/trusted-lookup`
- **Amends**: the follow-up line of `spec/designs/2026-12-30-trusted-members-design.md` §2; SPEC §15 (routes) and the trust sections; `spec/OPEN.md` (the parked automatic-lookup item); `docs/`

Marks: **[author]** decided by the author; **[call]** the agent's call, open to correction; **[measured]** probed against the real endpoint 2026-12-31 (unauthenticated GETs, no account involved); **[to check]** a live check still open.

## 1. Why

Option A (#189) has the user hand pcb the member's armored public key file, exported out-of-band (Proton's web app, `gpg --export`). Option B, parked in the 2026-12-30 design §2 [author]: **fetch a member's public key from Proton on first sight, show the fingerprint for confirmation, pin it. The verification stays offline, as here.** The manual export step disappears.

## 2. The endpoint, measured [measured 2026-12-31]

`GET {base}/pks/lookup?op=get&search=<address>`, no login, no credentials:

- **Found**: 200, `content-type: application/pgp-keys`, `content-disposition: attachment; filename="pubkey.asc"`, body one armored public key (primary + subkey). The response sets cookies (`Session-Id`, `Tag`): the client keeps no cookie jar.
- **Well-formed but nonexistent `@proton.me` address**: 200 with a **stable generated key whose UID is that very address** (the same key on repeated calls; another nonexistent address gets a different one). **A PKS key proves nothing about the address existing or being controlled by the member** — the fingerprint confirmation with the member out-of-band is the whole gate, as the 2026-12-30 anti-goal already says.
- **Non-Proton domain, or a malformed search** (no `@`): 404, body `No key found` (`text/plain`).
- **[to check]**: a real member's address (several keys returned?), 429 and `Retry-After` behaviour, key rotation. To run on an allowed host or by the reporter; never from a host listed in `~/.config/pcb-live/hosts`.

## 3. Decisions

- **Lookup and pin are separate operations** [call]: `pcb trust lookup EMAIL` fetches, validates, prints the fingerprint and **pins nothing** (exit 0, `--json` data `{email, fingerprint}`); `pcb trust add EMAIL --confirm FINGERPRINT` fetches again and **pins only if the fetched key's fingerprint matches** the confirmed one (compared case-insensitively, spaces ignored) — atomic fetch+verify+pin in one call, so nothing can change between the shown fingerprint and the pinned key. A mismatch pins nothing and names both fingerprints; it also catches a key rotation between lookup and confirm. Deviation from issue #190's sketch (`add` without `--key-file` fetching directly): the fingerprint must travel in `--json` **data**, not inside an error string (CONTRIBUTING's machine-readable rule), so the lookup is its own command. `add` with neither `--key-file` nor `--confirm` is a usage error (exit 2) pointing at the two ways; `--confirm` together with `--key-file` is a usage error too.
- **The confirmation is the fingerprint match, not a y/N prompt** [call]: it works identically on a terminal, non-interactive, with `--json`, through the daemon or in process, and signed out (PKS needs no login). A prompt would add a second, weaker gate beside the stronger one.
- **The fetch lives in the service layer** [call]: `Local.TrustLookup` / `Local.TrustAddFetched`, so the CLI, the control API and pcb-ui share one implementation and one validation path — the existing `publicKeyRing` refusals (one armor block, public material only, exactly one key) apply to fetched keys exactly as to key files. The Hub wraps them as it wraps `TrustAdd` (pick, `enter`, delegate, notify after): the account gate is an `RWMutex` whose write side **only account removal takes** (measured in `hub.go`), so the fetch runs under the read lock like every Hub call and blocks nothing but a concurrent removal.
- **PKS client** [call]: new package `internal/proton/pks`. Base URL = the account's configured Proton base URL (`[proton] base_url`, default `https://mail-api.proton.me`; the config already refuses non-HTTPS except loopback, so tests and the fake can serve it). 30 s timeout (enforced on a caller's client too), redirects never followed, no cookie jar (a caller's jar is dropped), `User-Agent: pcb/<version>`, response body capped at 1 MiB. 404 → "no key found for this address"; any other non-200 → an error naming the status class. 429 waits `Retry-After` (reusing `api.ParseRetryAfter`) up to **1 minute** and retries **once**; a longer asked wait, or a second 429, fails naming the server's wait (exit 20, "retry in …") — never an early retry [call, settled after review: a user-invoked fetch does not wait an hour, and the wait holds the account gate's read lock]. Network errors stay distinguishable from HTTP answers.
- **Invariants unchanged** [author, 2026-12-30 §2]: fetching automates **discovery, not trust** — nothing pins without the confirmed fingerprint; keys are per author **address**; the store is the same sealed `trusted.sealed` (envelope v1, aad `pcb-trusted/v1/`); trusted keys stay public-only and strictly separate from the account's own addresses; verification stays offline; authors neither ours nor trusted still never verify, never mark, and writes to their parts are still refused.
- **Parked** [call]: pcb noticing an unknown author itself and offering the fetch — the `pcb:not-ours` refusal does not name the author today, and naming it user-facing while logs keep IDs only needs the `WriteRefusal` `Reason`/`LogReason` plumbing traced (follow-up). Key-rotation policy beyond the mismatch refusal. WKD as an alternative lookup.

## 4. Surface

- **CLI**: `pcb trust lookup EMAIL`; `pcb trust add EMAIL --confirm FINGERPRINT`; `pcb trust add EMAIL --key-file PATH` unchanged. `--json` envelopes and the exit codes of `internal/exitcode`; flag misuse and the fingerprint mismatch are usage-class (2), like a bad key file today; a network or HTTP failure of the lookup is the environment preventing the operation (20) [call, to confirm against the CLI's error mapping during implementation].
- **Control API** (after the existing trust routes, all-POST table): `POST /v2/accounts/{id}/trust/lookup` body `{email}` → `{email, fingerprint}`; `POST /v2/accounts/{id}/trust/fetch` body `{email, confirm}` → the pinned `TrustedMemberView`.
- **pcb-ui**: the trusted-members add form gains a **Fetch** button beside the key-file row: with an email entered, it fetches and shows a confirmation dialog (the grouped fingerprint, "check it with the member before relying on it") with **Add**/**Cancel**; Add pins through the fetch+confirm call. The key-file add is unchanged. Fresh screenshots (`make screenshots`).

## 5. Tests

- **pks package** (`internal/proton/pks`, httptest): success returns the armored key; 404 → not-found error; 500 → status error; 429 with `Retry-After` retries once then fails; a redirect is not followed; an oversized body is refused; garbage armor is returned as-is (validation is the service's `publicKeyRing`, tested there); the search parameter is the canonical email, URL-escaped.
- **Service** (`internal/service/trust_internal_test.go`): lookup against an httptest base URL returns the fingerprint and writes nothing to `trusted.sealed`; add-fetched pins on match (list shows the member), refuses on mismatch and on rotation (store unchanged), refuses a fetched private key and a multi-block armor like `--key-file` does; the email is canonicalized as elsewhere.
- **Hub**: the fetch runs under the account gate's read lock like every Hub call (the write side is only removal), and the notify after it (tests in the style of `TestTrustChangeNotifiesOutsideTheAccountGate`; `TestTrustLookupDoesNotNotify` pins that a lookup notifies nothing).
- **CTL** (`internal/ctl/server_test.go`): the two routes, their bodies and errors; the client methods.
- **CLI** (`internal/cli/trust_test.go`): lookup text and `--json`; add `--confirm` success and mismatch; the flag-misuse usage errors; the suggested command shell-quotes the address.
- **UI** (`internal/ui`, `internal/ui/desktop`): the actions go through the hub; the pane's Fetch flow shows the confirmation dialog and pins on Add; the form follows the account switch and the busy set, as the key-file add does.

## 6. Docs

This design doc; SPEC §15 (the two routes) and the trust sections; `spec/OPEN.md` (the parked automatic-lookup item moves to done/parked remainder); `spec/mapping.md` if a refusal text changes; `docs/commands.md`, `docs/thunderbird.md#trusted-members-of-shared-calendars`, `docs/desktop.md`, `docs/security.md` (the fetched-key threat note: PKS answers for nonexistent addresses too, §2), `docs/status.md`, the README feature bullet, fresh screenshots.
