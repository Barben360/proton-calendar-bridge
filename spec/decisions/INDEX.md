# Decisions

| # | Title |
|---|---|
| [0001](0001-headless-single-binary.md) | Headless, single Go binary |
| [0002](0002-fresh-project-inspiration-not-copies.md) | Fresh project; inspiration, not copies |
| [0003](0003-mit-license.md) | MIT licence |
| [0004](0004-thunderbird-reference-agents-target.md) | Thunderbird is the reference client; AI agents are the main consumer |
| [0005](0005-test-account-only.md) | Live tests only on a dedicated test account |
| [0006](0006-jscalendar-internal-model.md) | JSCalendar (RFC 8984) as the internal model (superseded for v1 by 0012) |
| [0007](0007-scope-caldav-only.md) | Scope: a connectable CalDAV interface, nothing more |
| [0008](0008-official-client-identity-accepted.md) | An official client identity is acceptable if needed |
| [0009](0009-deployment-agnostic.md) | Runs anywhere; exposure is a network matter |
| [0010](0010-login-modes.md) | Login modes: password, password + TOTP |
| [0011](0011-client-identity.md) | Client identity: Other by default (provisional) |
| [0012](0012-icalendar-native-model.md) | iCalendar-native model for v1 (accepted) |
| [0013](0013-viewable-caldav-credentials.md) | CalDAV credentials can be shown again, Bridge-style (accepted) |
| [0014](0014-several-accounts-per-process.md) | Several Proton accounts per process; per-account CalDAV URLs (accepted) |
| [0015](0015-pcb-ui.md) | pcb-ui: a separate cgo binary running the daemon in process; the keyring sealer (accepted) |
| [0016](0016-mcp-adapter.md) | An MCP adapter for agents, over stdio and remote; amends 0007 (accepted, built in M8, live session run 2026-11-13/14) |
| [0017](0017-release-process.md) | Tag-driven releases, attestations instead of minisign, a public image pushed on release; amends SPEC §3 and §13 (accepted, built, released as v0.1.0) |
| [0018](0018-windows-port.md) | Windows port: `pcb-ui` started at login (no service), a private named pipe, DPAPI, a native `pcb-ui` build; amends SPEC §3, §13 and 0015 (accepted, built, live check passed; its "Next" 1 by 0020) |
| [0019](0019-update-check.md) | Tell that a newer stable release exists: pcb-ui, `pcb doctor`, `pcb version --check`, from GitHub's `releases/latest` redirect; amends SPEC §3, §13, §19 and 0015 (accepted, built) |
| [0020](0020-windows-msi.md) | Windows installer: a per-user WiX MSI (`pcb-ui` required, `pcb` optional on the user's `PATH`, a Start-menu shortcut, Start at login); amends 0018 and SPEC §13 (accepted, built, live check passed) |
| [0021](0021-two-password-mode.md) | Two-password mode supported: the mailbox password asked after the 2FA code, never stored; unattended relogin reuses the sealed key passphrase; amends 0010 and SPEC §3, §5.2 (accepted, built) |
| [0022](0022-crash-reports.md) | Crash and error reports kept on disk and sent to the author's Bugsink only after a yes (allow-listed fields, `pcb crash-reports`, pcb-ui dialog); amends SPEC §19 and 0015 (accepted, built) |
| [0023](0023-calendar-query.md) | CalDAV `calendar-query` to RFC 4791 (filters, time ranges over recurrences, `expand`, partial retrieval), for clients other than Thunderbird; amends SPEC §6, §9 and E08 (accepted, built) |
| [0024](0024-free-busy-and-expand-property.md) | CalDAV `free-busy-query` (one VFREEBUSY by RFC 4791 §7.10's table) and `expand-property` (RFC 3253 §3.8) on every resource, the last reports RFC 4791 requires; amends SPEC §9, E08 and 0023 (accepted, built) |
| [0025](0025-invitations.md) | Invitations served as invitations, and answered from a calendar app or an agent behind a per-account answers switch: one REPLY email per answer through Proton's mail API, then the status, exactly once; organising meetings left to phase 3; amends SPEC §3, §9, §12 (accepted, built on `feat/invitations`, live checks E20 and E21) |
| [0026](0026-macos-port.md) | macOS port: `pcb-ui.app` started by a LaunchAgent (no service), the sealing key in the login keychain through `security`, ad-hoc signed; amends SPEC §3, §7.3, §13 and 0015 (accepted, built, tested in CI only) |
| [0027](0027-alias-invitations.md) | Invitations received on a SimpleLogin alias: behind a per-account aliases switch, pcb reads the forwarded calendar emails, adds and updates the events, and answers as the alias; amends 0025 (accepted, built, live check passed) |
| [0028](0028-delete-invitations.md) | Someone else's invitation can be deleted: one still to come is declined first, by email, when the answers switch is on; amends 0025 (accepted, built, live check to come) |
