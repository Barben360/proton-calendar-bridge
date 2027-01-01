# Commands

Every `pcb` command, how to pick the account a command acts on, the `--json` output and the exit codes. Scripts and agents can rely on the last two: they never change.

## The commands

### Log in and out

| Command | What it does |
|---|---|
| `pcb login` | Prompts for what is missing; or set `PCB_USERNAME`, `PCB_PASSWORD`, `PCB_TOTP`, `PCB_MAILBOX_PASSWORD`. A two-password account is asked for its mailbox password after the 2FA code (no echo, 3 tries). The username decides: a known address is a relogin, a new one adds an account. |
| `pcb login --username alice` | The username may be a flag (default: `$PCB_USERNAME`, else asked). |
| `pcb login --password-fd 3 3<pwfile` | Reads the password from a file descriptor: the password never goes in a flag. On Windows only `0`, `1` or `2` (the standard handles; another number is refused): `cmd /c "pcb login --password-fd 0 < pwfile"` hands the file's bytes as they are. Not `Get-Content pwfile \| pcb …` in Windows PowerShell 5.1: its pipe re-encodes as ASCII (`$OutputEncoding`) and mangles a non-ASCII password (PowerShell 7 sends UTF-8). |
| `pcb login --mailbox-password-fd 4 4<mbfile` | Reads the mailbox password of a two-password account (the second password, which decrypts your data) from a file descriptor, ahead of the prompt. Wins over `PCB_MAILBOX_PASSWORD`; not the same descriptor as `--password-fd` (exit 2). An account in single-password mode ignores it. On Windows a non-interactive login pipes the login password on descriptor `0` and gives the mailbox password through `PCB_MAILBOX_PASSWORD`. |
| `pcb login --unattended-relogin` | Stores the credentials so pcb can log in again without you. |
| `pcb login --non-interactive` | Never prompts: exits 10 naming what is missing. `--non-interactive` is accepted by every command. |
| `pcb login resume --captcha-token T` | Finishes a login after you solved the CAPTCHA Proton asked for. |
| `PCB_TOTP=<code> pcb login resume --totp` | Finishes a login that waits in the daemon for its 2FA code (from `$PCB_TOTP`, else asked; never an argument). |
| `PCB_MAILBOX_PASSWORD=<password> pcb login resume --mailbox-password` | Finishes a login that waits in the daemon for its mailbox password (from `--mailbox-password-fd`, else `$PCB_MAILBOX_PASSWORD`, else asked; never an argument). A wrong password keeps the login waiting, with no new Proton login; after 3 wrong ones the login is cancelled. |
| `pcb logout [--yes]` | Revokes the session, through the daemon when it runs; `--yes` discards a store this pcb cannot read. It also drops the answers to invitations not yet finished and their activity, and turns the answers and aliases switches off; it names the unfinished answers it dropped, and `--json` adds them as `answers_dropped` (`{not_sent, outcome_unknown, not_recorded, unreadable}`, absent when none). |

Details: [security](security.md#log-in).

### Accounts

| Command | What it does |
|---|---|
| `pcb account list` | Every account: local ID, address, phase, CalDAV on or off, MCP off, read-only or read-write, answers and aliases on or off, last sync. `--json` adds `proton_adds_invitations`: Proton's own "add invitations to the calendar" setting as the last sync read it (`true` or `false`; `null` when not read yet). A pending add, stopped by a CAPTCHA, is listed too. |
| `pcb account caldav on\|off` | The account's CalDAV switch. Off, its CalDAV clients are refused; its sync pauses only when MCP is off too. |
| `pcb account mcp off\|read-only\|read-write` | What agents may do with the account, whatever their profile or token. Off, they do not see it, and its sync pauses only when CalDAV is off too. Read-only, they read it and every change is refused. Read-write, they do what their profile or token allows (the default; `pcb mcp`'s default profile allows every tool, asking you before a delete or an answer). `on` means read-write. |
| `pcb account answers [on\|off]` | The account's answers switch, off by default: on, the answers your calendar apps give to invitations are sent by email from your Proton address. Turning it on needs Proton to allow mail for the account (pcb asks Proton once, when you turn it on): without it the command fails with exit code 10, "Proton does not let pcb send email for this account", and the switch stays off. Turning it off waits for an answer being given, then drops the answers pcb has not finished. With no `on` or `off` it shows the switch, whether Proton lets pcb send email (`unknown` when no `pcb serve` is running to ask; a running one asks again every 10 minutes, so a change at Proton shows within that time), the address the replies usually come from (each leaves from the address you were invited on, which may be an alias) and the last 100 entries of the activity (one answer writes several), newest first: what was sent, not sent, waiting at Proton, recorded or given up, and what pcb did with the invitations sent to your aliases, one line each. It reads the account's own files when no daemon runs, and fails (exit 10 or 20, with the cause) rather than show an empty activity when they cannot be opened. `--json` gives `{on, mail_available, from, activity[]}`, each entry `{at, kind, title, counterparty, text}`; `title` and `counterparty` are as the organizer wrote them, `text` is one clean line. `pcb account list --json` shows the switch as `answers`. |
| `pcb account aliases on\|off` | The account's aliases switch, off by default: on, pcb reads the invitations SimpleLogin forwards from your aliases, adds their events to your calendar and keeps them up to date ([what it does, and its limits](thunderbird.md#invitations-sent-to-a-simplelogin-alias)). It does so while pcb serves (`pcb serve`, `pcb-ui`), and pauses with the sync when CalDAV and MCP are both off. Turning it on needs Proton to allow mail for the account: without it the command fails with exit code 10, "Proton does not let pcb read email for this account", and the switch stays off. Answering these invitations needs `pcb account answers on` too. Turning it off leaves the events in place, no longer updated. `pcb account list --json` shows the switch as `aliases`; `pcb account answers` lists what was added, updated, cancelled or ignored. |
| `pcb account restart` | Serves an account again after it stopped on an error (`pcb status` shows it as `account-stopped`). |
| `pcb account remove [--yes]` | Signs the account out, then deletes its directory (its cache and CalDAV passwords too). |

### Status and checks

| Command | What it does |
|---|---|
| `pcb status` | Every account's login; with pcb serving, its live state too (listener, per-calendar sync and write gate, the running pass with its calendar and the events listed so far, alerts). |
| `pcb status --daemon` | Exits 20 when no daemon answers (the container's health check). |
| `pcb doctor` | Every check (service, daemon, listener, certificate, clients included), with the fix. With no daemon running, the `caldav listener` line tries to bind the port and fails (exit 20) when another program holds it; `control socket path` fails when the state directory makes the socket path too long (107 bytes on Linux; set `PCB_STATE_DIR`). On Windows also the access lists, `elevated`, `dpapi key`, `time zone` and `start at login`; its `service` line says `no service on Windows: pcb-ui's Start at login runs it`. Exits 0 unless a check fails, 10 when you must act, 20 when every failed check may pass without you (the daemon unreachable, or an answer to an invitation that pcb is retrying by itself). Its last line, `update`, warns when a newer stable release exists (the fix: its page and how to update), and is skipped when switched off, on a dev build or when github.com does not answer: it never changes the exit code. |

### Calendars and events

| Command | What it does |
|---|---|
| `pcb calendar list [--json]` | The calendars; read-only ones show `read_only`. |
| `pcb sync [--full]` | Fills or refreshes the local event cache from Proton. Not needed while `pcb serve` runs: it syncs by itself, so `pcb sync` exits 0 and says so. |
| `pcb sync --watch --interval 30s` | Keeps the cache current until Ctrl-C (at least 10s; not with `--json`). |
| `pcb event list --calendar NAME [--from 2026-11-01] [--to 2026-12-01]` | Cached events, no network call. |

### CalDAV clients

| Command | What it does |
|---|---|
| `pcb client show [NAME] [--reveal]` | URL, username, password and TLS fingerprint of a client. `NAME` defaults to `default`, else the only client (exit 10 when there are several and none is `default`); `--reveal` puts the password in `--json`. |
| `pcb client add NAME` | Another CalDAV app password, one per device. Needs an account (exit 10 `no account` before the first `pcb login`), not a signed-in one: it works while the account is signed out. |
| `pcb client rotate NAME` | A new password; the old one stops working at once. |
| `pcb client list` | The clients, never their passwords. |
| `pcb client remove NAME\|ID` | Its password stops working at once, even for a running `pcb serve`. |

Details: [Thunderbird](thunderbird.md#caldav-app-passwords).

### Trusted members of shared calendars

| Command | What it does |
|---|---|
| `pcb trust add EMAIL --key-file PATH` | Trusts a member of a calendar shared with you: pcb verifies the parts they authored with their public key before re-signing them, so your calendar apps can edit their events (a meeting they organised with attendees stays an invitation). `EMAIL` is the member's address as the calendar names it; `--key-file` is the path of their armored public key (ask the member to send it: exported from Proton's web app, or with `gpg --export` on their machine). pcb prints the key's fingerprint: check it with the member before relying on it. A part unsigned or not verifying is still refused, and so is any author neither yours nor trusted. Adding the same address again replaces its key. The change takes effect at the next sign-in. Off by default: with no trusted member, pcb refuses those edits as before. `--json` gives the member `{email, fingerprint, added}`. The key can also be fetched from Proton instead: see the next two rows. |
| `pcb trust lookup EMAIL` | Fetches `EMAIL`'s public key from Proton's key server (no sign-in needed) and shows its fingerprint, pinning nothing. Proton's server answers even for an address that does not exist, so a fetched fingerprint proves nothing on its own: check it with the member, then pin the key with `pcb trust add EMAIL --confirm FINGERPRINT`. `--json` gives `{email, fingerprint}`. |
| `pcb trust add EMAIL --confirm FINGERPRINT` | Trusts the member with the key fetched from Proton's key server, pinned only when its fingerprint matches `FINGERPRINT` (compared case-insensitively, spaces ignored) — the fingerprint `pcb trust lookup EMAIL` showed and you checked with the member. A mismatch pins nothing and names both fingerprints; a key rotated between the lookup and the confirm pins nothing too. `--json` gives the member `{email, fingerprint, added}`. |
| `pcb trust list` | The trusted members: address, key fingerprint, added date. `--json` gives `{members: [{email, fingerprint, added}]}`. |
| `pcb trust remove EMAIL` | Stops trusting the member: pcb refuses to edit their events again. The change takes effect at the next sign-in. `--json` gives the remaining `{members: [...]}`. |

Details: [Shared calendars](thunderbird.md#trusted-members-of-shared-calendars).

### Serve and run as a service

| Command | What it does |
|---|---|
| `pcb serve [--listen HOST:PORT] [--wait-for-login] [--log-level LEVEL]` | Sync loop, CalDAV listener and control socket until Ctrl-C ([Thunderbird](thunderbird.md#what-pcb-serve-does)). |
| `pcb install [--user\|--system] [--plan]` | Runs `pcb serve` as a systemd service: `--user` (the default) for the caller's systemd user manager, `--system` for the system service (runs as the pcb user; needs root); `--plan` prints the steps without changing anything ([service](service.md)). |
| `pcb uninstall [--user\|--system] [--delete-data [--yes]] [--plan]` | Removes the service, and with `--delete-data` the data; `--yes` confirms `--delete-data` without asking; `--user` and `--system` pick which service to remove (without either, the installed one) ([service](service.md#uninstall)). |
| `pcb service start\|stop\|restart\|status\|logs [-f] [--user\|--system]` | Manages the installed service: `--user` or `--system` picks which one (without either, the installed one); `-f` (`--follow`) keeps `logs` open. |

On macOS there is no service either: the same commands exit 20 with `no service on macOS` and the same hint, and `pcb uninstall` turns "Start at login" off when it starts the installed app.

On Windows there is no service: `pcb install` and every `pcb service` command exit 20 with `no service on Windows`, hint `use pcb-ui; "Start at login" runs it at each login`. `pcb serve` runs in a terminal (Ctrl-C stops it). `pcb uninstall` stops nothing and refuses (exit 20) while `pcb-ui`, `pcb serve` or an agent session (`pcb mcp`) serves the state; it turns `pcb-ui`'s "Start at login" off (deletes its Run value) when that value starts the `pcb-ui.exe` beside this `pcb.exe` on the default directories, and keeps it otherwise, saying why. With `--delete-data` it also logs out and deletes the config and state directories, the sealing key included ([install](install.md#remove-it-from-windows)).

### Agents

| Command | What it does |
|---|---|
| `pcb mcp [--profile full\|read-only] [--allow CAPS] [--account A]` | MCP for the agent that runs it, on stdin and stdout; `full`, the default, allows everything but the two `unconfirmed-*` capabilities, `read-only` reading and starting a login ([agents](agents.md)). |
| `pcb mcp token add NAME --allow read` | A remote agent's bearer token, printed once. `--allow` takes `freebusy`, `read`, `write`, `delete`, `unconfirmed-delete` (deletes, and series changes that remove future occurrences, without asking you, for a client that cannot ask), `respond` and `unconfirmed-respond` (answering invitations over MCP; the second without asking you). `--account ADDRESS` and `--calendar ID` (repeatable) narrow what it reaches, `--expires 30d` limits its life, `--plan` shows it without creating it. |
| `pcb mcp token list`, `pcb mcp token remove NAME [--yes]` | List the tokens (never their values), remove one; `--yes` removes without asking (required without a terminal or with `--non-interactive`, exit 10). |
| `pcb mcp legacy on\|off\|status` | For MCP clients that give their model only the text of a result: on, every tool result repeats its data as JSON text. Off by default; it counts from the next call, for every agent (kept in `mcp.json` in the state directory). ([agents](agents.md#results)) |

### Other

| Command | What it does |
|---|---|
| `pcb version` | The build's version. No network call. |
| `pcb version --check` | Also asks github.com whether a newer stable release exists: `update available: vX.Y.Z <release page>` with how to update this install (the `install.sh` line on Linux and macOS, pulling the image in the container), or `up to date`, `check skipped: dev build`, `check failed: …`. Exits 0 in every case; with `--json`, `data.update` holds `latest`, `url`, `available`, `hint`, `error`. |
| `pcb update-check on\|off\|status` | The daily update check of `pcb doctor` and `pcb-ui` (kept in `update.json` in the state directory). `PCB_UPDATE_CHECK=off` turns it off for one process. ([security](security.md#the-update-check)) |
| `pcb crash-reports status\|show\|send\|discard\|always\|ask\|never` | The crash reports pcb kept. `status` (which `always`, `ask`, `never` and `discard` also end with) gives the mode, the `PCB_CRASH_REPORTS` override, how many wait and `build_has_address`; `show` prints them as they would be sent (with `--json`, the events themselves); `send` sends them now whatever the mode (exit 40 when some are left, for example past the daily limit or while the server asks pcb to wait); `discard` deletes them; `always`, `ask` and `never` set the mode (`never` also deletes those waiting). A build without a crash report address (built from source) keeps none; `send` with reports waiting exits 20 saying so, and with none says `no crash report waiting` (exit 0). ([security](security.md#crash-reports)) |

## Choose the account

With several accounts, a command about one account names it: `--account ADDRESS|LOCAL-ID`, or the environment variable `PCB_ACCOUNT`.

This applies to `logout`, `login resume`, `status`, `calendar list`, `event list`, `sync`, `client ...`, `trust add|list|remove` and `account caldav|mcp|answers|aliases|restart|remove`. `pcb login` takes no `--account`: the username chooses.

| Accounts | No account named | A selector that names no account |
|---|---|---|
| none yet (or only a pending add) | exit 10, `no account`, hint `add one with pcb login` | exit 2 |
| one (a pending add does not count) | that account | exit 2 |
| several | exit 2: `several accounts: name one with --account`, and the list (`--json`: `data.accounts`) | exit 2 |

## JSON output

Every command has `--json`. It prints one envelope on stdout and nothing else, with one exception: `--help` and `pcb help` always print the usage text (exit 0), because an envelope around help text adds nothing for a script or an agent.

```json
{"schema_version": 2, "command": "...", "ok": true, "data": {}}
```

- On failure `ok` is false and `error` is set. An envelope can carry `data` and `error` together: a CAPTCHA puts `captcha_token`, `captcha_url` and `captcha_retry_at` (when the retry with that token may reach Proton) in `data`; a partial sync its counts.
- `--json` exit codes are the same as without it.

### Schema version 2

The schema is version 2 since the multi-account layout:

- `pcb status` data is `{daemon, accounts[], alerts}`, plus `listener` (and `mcp`) while a daemon answers: without one there is no listener to report, so the key is absent; an account's login fields moved under `accounts[].login`;
- `pcb doctor` names each per-account result `<address>: <check>` (the local ID when the account has no address).

## Exit codes

The same failure has the same code in every command, with `--json` or without.

| Code | Means | Examples |
|---|---|---|
| `0` | done | |
| `2` | bad invocation: unknown command (the hint names the group's help and its commands), flag or argument | several accounts and none named; a selector that names no account |
| `10` | you must act: answer, type a secret or run something | a login; a lost or unreadable key file; a `secrets.sealed` or `state.json` written by a newer pcb (upgrade pcb) |
| `20` | blocked: the machine or the environment prevents the operation; often transient (retry) | no daemon; the port in use; another `pcb serve` running; a Proton call past its 30 s deadline |
| `30` | failed and rolled back | reserved: no `pcb` command returns it yet |
| `40` | partly done and resumable | a `pcb install` or `pcb uninstall` step failed (finished steps are kept: run it again); `pcb sync` where some calendars failed (`N of M calendars failed to sync`) |

systemd does not restart the service on 10: it is a fault you must repair. Docker does ([container](container.md#when-the-container-stops-or-restarts-in-a-loop)).

An unexpected error with no code of its own exits 20. So does a bug that makes a command panic: with `--json` the one envelope says `internal error`, and the stack goes to stderr, never to stdout. In `pcb serve` and `pcb-ui`, a bug in one account's sync loop stops that account (`account-stopped`, exit code 20, `internal error`) while the others keep serving.

## Warnings

Warnings from the code that runs a command (a clock set back, a client that could not be created) go to stderr as `Warning: …`, also with `--json`.

## Notes

- **Do not downgrade.** A pcb from before CalDAV passwords could be shown again refuses the version 2 `clients.json` later versions write, and a single-account pcb cannot use the per-account layout a multi-account version moves the state to ([install](install.md#no-downgrade-after-the-multi-account-layout)).
- **A signed-out account from before the upgrade.** An account that was signed out when the upgrade moved it to the per-account layout has no address: the first `pcb login` of an address pcb does not know takes it over, with its CalDAV clients. If that login is a different Proton account, the old Thunderbird password would read the new account's calendars: run `pcb client rotate NAME` for each client (`pcb client list`).
- **`pcb client show` without a daemon** builds the URL from `config.toml`, so it ignores a `pcb serve --listen` override; with one running it prints the daemon's own listener.
- **A missing key file.** With no key file but with `secrets.sealed` present, `pcb client add` and `pcb client rotate` refuse (exit 10): minting a new key would make the stored session unreadable. Restore the key file, or run `pcb logout` then `pcb login`.
