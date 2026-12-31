# Security and secrets

How pcb handles your Proton password, 2FA code and session, where it keeps the sealing key (a key file or the desktop keyring), how CalDAV passwords are stored, and how the certificate is checked.

## Log in

### Where secrets come from

Secrets never come from a flag. They come from:

| Source | How |
|---|---|
| a terminal prompt | `pcb login` asks for what is missing |
| a file descriptor | `pcb login --password-fd 3 3<pwfile` |
| a file descriptor | `pcb login --mailbox-password-fd 4 4<mbfile`, the mailbox password of a two-password account |
| the environment | `PCB_USERNAME`, `PCB_PASSWORD`, `PCB_TOTP` (a code or an `otpauth://` URI), `PCB_MAILBOX_PASSWORD` (two-password accounts only); a template is `scripts/pcb.env.example` |

### Login through the daemon

When `pcb serve` runs (or the service, or `pcb-ui`), `pcb login` goes through it, over a control socket only its own user can open (a named pipe on Windows, [below](#on-windows-files-and-the-pipe)).

- A login that waits for its 2FA code, or for the mailbox password of a two-password account, stays in the daemon for 5 minutes in all. `PCB_TOTP=<code> pcb login resume --totp` or `PCB_MAILBOX_PASSWORD=<password> pcb login resume --mailbox-password` finishes it; neither is ever an argument. A wrong mailbox password is checked on your machine and costs no new Proton login; the third wrong one cancels the login.
- With no daemon, `pcb login` says so and logs in on its own.

### Unattended relogin

```sh
pcb login --unattended-relogin
```

It seals the password and, with 2FA, `PCB_TOTP` as an `otpauth://` URI (a one-time code is refused). A session Proton ends is then repaired by one automatic login, at most one per 60 s.

A two-password account works too, and the mailbox password is never stored: pcb keeps the key passphrase derived from it, sealed like the password, and a relogin checks that it still opens the account's keys. If you change the mailbox password in Proton, the relogin stops with "the mailbox password or the account keys changed" and `pcb login` (you, with the new mailbox password) repairs it.

Without it, a login stores tokens only, and you log in again when Proton ends the session. `pcb login resume` takes the same flags.

Only `pcb login` offers it. `pcb-ui` and the login page an AI agent opens never store your password: a login there turns unattended relogin off for that account, and `pcb login --unattended-relogin` turns it back on.

### Scripts: `--non-interactive`

`--non-interactive` never prompts: it exits 10 naming what is missing, or the CAPTCHA URL and the `pcb login resume` command to run.

### CAPTCHA, timeouts and rate limits

- **CAPTCHA.** Solve it, then press Enter at the `pcb login` prompt, or run `pcb login resume --captcha-token T`. With `--json` the envelope carries `captcha_token` and `captcha_url` in `data`. A login that hits a CAPTCHA while the stored session is still working leaves that session as it was.
- **Spacing.** pcb starts at most one login attempt per 60 s. A retry with the token of the CAPTCHA Proton just asked for comes sooner: 10 s after the previous attempt, and `pcb login` and the desktop window say how long they wait when you solved it faster. Any other token waits the full 60 s, a token already sent to Proton included: a rejected one is not retried every 10 s.
- **A login waiting for its code survives a refused retry.** A second `pcb login` (or a wizard retry) inside the 60 s is refused and leaves the login waiting for its 2FA code or mailbox password as it was; once the 60 s have passed, a new login replaces it.
- **A Proton error after the password.** A 5xx, a timeout or a network error while Proton is asked for the 2FA code, the key salts or the user keeps the login waiting for its 2FA code (the session is valid and a code may be spent): submit the code again in a moment. After 3 such errors the login is cancelled, as it is after 3 wrong codes. When the error is a 429 on the 2FA code, the code is not sent again before Proton's `Retry-After` is over (the submit is refused with the wait), and a wait longer than the login's 5 minutes cancels it.
- **Timeouts.** Each Proton call of a login has a 30 s deadline: exit 20, run the command again.
- **Rate limits.** A Proton 429 names the wait (`Retry-After`). When Proton answers a login, or the 2FA code of a login, with a 429, pcb records the wait (at most one hour) next to the login spacing: no login, automatic relogin included, starts before it is over, even from another process or after a restart, and the refusal says how long is left. A GET that Proton answers 5xx with a `Retry-After` is not resent before it either; one over 60 s is reported at once.

## Log out

`pcb logout` revokes the session, through the daemon when it runs.

- When the stored secrets were written by a newer pcb or another sealer, pcb cannot revoke the session. It says so, asks you to end the session in the Proton web app (Settings, Security, Sessions), then to type `discard` (or run `pcb logout --yes`) to remove the local files.
- If another process is syncing, the logout finishes and tells you to run it again once that process stops.
- `pcb logout` keeps the CalDAV clients and the key; `pcb uninstall --delete-data` removes them.
- It also keeps the trusted members of shared calendars (`trusted.sealed`): the list is your configuration, like the CalDAV clients, and a change to it takes effect at the next sign-in. Removing the account deletes it with the account.
- `pcb logout` also deletes the answers to invitations pcb has not finished and their activity, and turns the account's answers switch off: an answer given under one session is never emailed from a later one. When it drops unfinished answers it says so, one line per kind: those that may or may not have been emailed (check Proton Mail's Sent folder; one not sent is left in Drafts), those that left by email (or needed none) but that your Proton calendar does not hold yet, and those dropped before any email left (answer them again once signed in). Signing out in pcb-ui says the same.
- It also turns the aliases switch off and deletes what pcb kept about the invitations sent to your aliases (`aliases.sealed`). Their events stay in your calendar.
- It deletes what pcb kept about [the emails to your meetings' guests](#email-to-the-guests-of-your-meetings) (`invites.sealed`) and turns that switch off. When something was unfinished it says so, one line per kind: changes that may or may not have been emailed (check Proton Mail's Sent folder; one not sent is left in Drafts), changes your guests were told of but that your Proton calendar does not hold, changes dropped before any email left (make them again once signed in), and how many guests were not told or not invited.

## The sealing key

pcb seals your Proton session (and, with `--unattended-relogin`, your credentials) in `secrets.sealed`, and the CalDAV passwords in `clients.json`, with one key. That key is either:

- a **key file**, by default in the config directory, beside the data; set `[secrets] key_file` to keep it on another mount ([container](container.md#the-key-file));
- or an item in the **desktop keyring** ([below](#the-desktop-keyring-secret-service)), which on macOS is the login keychain ([below](#on-macos-the-keychain));
- or, on Windows, a key **protected by DPAPI** for your Windows account ([below](#on-windows-dpapi)).

The key file must be exactly 32 bytes, and readable by pcb's user only: pcb refuses a key file others can read (mode 0444 included; on Windows, an access list that lets another account in).

| Problem | What happens |
|---|---|
| the key file is lost or unreadable | exit 10; `pcb doctor` says so on its `key file` line |
| the key has the wrong size | exit 10, with its size |
| no key file, but `secrets.sealed` present | `pcb client add` and `pcb client rotate` refuse (exit 10): minting a new key would make the stored session unreadable. Restore the key file, or run `pcb logout` then `pcb login`. |
| `secrets.sealed` or `state.json` written by a newer pcb | exit 10: upgrade pcb |

## The desktop keyring (Secret Service)

A state created on a desktop session whose keyring (GNOME Keyring, KWallet) is unlocked keeps its sealing key there, as one item named `pcb sealing key`, instead of a key file beside the data.

### Choose the backend

`[secrets] backend` in `config.toml` chooses, **once, when the state is created**:

| Value | Effect |
|---|---|
| `auto` (default) | the keyring when an unlocked one answers within 2 s, else the key file |
| `keyfile` | always the key file |
| `secret-service` | the keyring; refuses to create the state (exit 10) when the keyring cannot be used |

- The choice is recorded in `layout.json` and never probed again: an existing state, one created before the keyring sealer included, keeps its key file.
- The first command that opens a new state decides, so run it where you want it. A `pcb status` over SSH, without a session bus, fixes the key file.
- `pcb doctor` shows `sealer:`, and says `not chosen yet` before that first command.
- When `auto` falls back to the key file it says why: a warning in the log (`Warning: sealer chosen ...` on a command's stderr) and `pcb doctor`'s `sealer: keyfile (chosen at creation: <reason>)`.

Check that the login keyring is unlocked (Seahorse, Passwords, Login) before the first start.

### What the keyring protects

`pcb` and `pcb-ui` both open what the other sealed. Any process of your login session can read the item, so against a same-user process it is no stronger than a key file; it keeps the key off the disk beside the data.

### When the keyring is locked

A locked keyring (a service started before you logged in) is not an error to fix. The account waits, shows the alert `keyring-locked`, makes no Proton login, and retries every 30 s until you unlock it. pcb never prompts for the keyring.

### When the keyring is not available

When no keyring answers at all (`pcb` over SSH, or a service started outside the desktop session), commands on a keyring state exit 20 with `the desktop keyring is not available` and the hint to run pcb inside the desktop session.

`pcb status` shows `secrets: keyring-unavailable` and the alert `keyring-unavailable`, never `needs-login`: the stored session is intact, so do not log out.

A login checks the keyring first and, when it is locked or not available, refuses before contacting Proton.

### Removing the keyring item

- `pcb uninstall --delete-data` removes the item (a `remove keyring` step after the state directory). When the keyring is locked or not available it deletes the data anyway, and its output says how to delete the item by hand in Seahorse.
- `pcb account remove` keeps it, since the key belongs to the state.

## On macOS: the keychain

On macOS the desktop keyring is your login keychain: a new state keeps its key there as the item `pcb sealing key`, whose account is the state directory. Everything in the section above holds, with these differences:

- `[secrets] backend = "secret-service"` means the keychain. `auto` takes it when it is unlocked, as it is once you have logged in, else the key file.
- pcb reads and writes the item through macOS's own `security` command. Any program running as you can do the same without a question from macOS, as with the Linux keyring: the keychain protects the key against other accounts and against a copy of the disk, not against your own programs.
- pcb checks that the keychain is unlocked before it uses it, so macOS does not ask for its password: on a locked keychain, or one that does not answer in time, it waits with the alert `keyring-locked`.
- To delete the item by hand, use Keychain Access.

## On Windows: DPAPI

On Windows a new state keeps its sealing key in `secrets.key.dpapi` in the state directory (`%LOCALAPPDATA%\pcb`), encrypted by Windows for your account (DPAPI): only your Windows account, signed in, can decrypt it, and a copy of the file opens nowhere else.

`[secrets] backend` chooses, once, when the state is created:

| Value | Effect |
|---|---|
| `auto` (default) | DPAPI |
| `keyfile` | the key file, a plain 32-byte key whose access list lets only you in (portable, so back it up like a password) |
| `secret-service` | refused, exit 10: Windows has no desktop keyring |

- As with the key file, any program running as you can use the key: DPAPI protects it against other accounts and against a copy of the disk, not against your own processes.
- When Windows cannot decrypt the key in the current session (you signed in without your password, for example over SSH with a key), commands exit 20 with `DPAPI could not unprotect the sealing key for this Windows user`, and `pcb status` shows `secrets: key-unavailable` and the alert `key-unavailable`, never `needs-login`. Nothing is lost: sign in to Windows once with your password, then retry. Do not log out. Creating the key at the first login fails the same way (exit 10, `DPAPI could not protect the sealing key`).
- A reset Windows password (by an administrator, not changed by you) or a new Windows profile loses the key for good: if `key-unavailable` stays after a sign-in with your password, run `pcb logout`, then `pcb login`.
- `pcb uninstall --delete-data` deletes the key with the state directory.

### On Windows: files and the pipe

- **Directories.** Every directory pcb creates (the state and config directories and its own subdirectories, the logs directory included) gets its own access list, not inherited from their parent: full control for your Windows account and for the system (`SYSTEM`), nothing else, with your account as their owner, also when pcb runs as administrator. What they hold inherits that list.
- **Checks.** Where Linux checks a file's mode or owner, Windows checks its access list: a file or directory that lets in an account other than yours, `SYSTEM` or `Administrators` is refused with the same exit codes, and `pcb doctor` prints the `icacls` command that removes that account. A directory must be owned by you (or by Administrators, accepted only while pcb itself runs elevated).
- **Elevated runs.** pcb does not refuse to run as administrator, but `pcb doctor` warns: run it from a normal terminal.
- **The control pipe.** The CLI reaches `pcb-ui` or `pcb serve` over a named pipe whose access list lets only your account in, and which refuses connections from other machines. The bridge checks the account of each client, and the CLI checks that the pipe is owned by your account before it sends anything (a login or a 2FA code crosses it): a pipe owned by another account is refused (exit 20).

### A state moved between systems

A state sealed by the macOS keychain or a Linux desktop keyring opens only where that keyring is: copied elsewhere, its key is missing. A state created on Windows with DPAPI cannot be opened on Linux or macOS, and a state sealed by a Linux desktop keyring cannot be opened on Windows: pcb exits 10 and names the system the state was created on. Use it there, or move the state directory aside and run `pcb login` to start a new one. A key-file state moves with its key file.

## CalDAV passwords

Each CalDAV app password is 24 random bytes (base64url), kept in `clients.json` (0600; on Windows, the state directory's private access list) in the state directory twice:

- as a salted SHA-256, for the check;
- sealed with the key that seals your Proton session, so `pcb client show` can print it again.

Whoever can read both the state directory and that key can read these passwords; the same access already exposes the Proton session. Clients created by a version from before passwords could be shown again keep only their hash. Managing them: [Thunderbird](thunderbird.md#caldav-app-passwords). Why they can be shown again: [viewable CalDAV credentials](../spec/decisions/0013-viewable-caldav-credentials.md).

## Trusted members of shared calendars

Trusting a member ([Thunderbird](thunderbird.md#trusted-members-of-shared-calendars)) means pcb will re-sign the parts that member authored, so the binding between their address and their public key is the whole security of the feature:

- The list lives in the account's `trusted.sealed`, sealed with the same key as your Proton session: another local process cannot add a member unnoticed. It survives signing out and is deleted with the account.
- Only public keys are accepted, when added and when loaded: a key carrying private material is refused, so trusting a member never puts their private key on your machine, and a file holding several keys is refused outright.
- The fingerprint is shown at add, in `pcb trust list` and in pcb-ui: check it with the member through a channel you trust before relying on it — a key file could have been swapped on its way to you. pcb cannot check it for you.
- A key can also be fetched from Proton's key server (`pcb trust lookup`, or the Fetch button in pcb-ui), but a fetched key proves nothing on its own: the server answers even for a well-formed address that does not exist, with a generated key. The fingerprint check with the member is the whole gate. Only `pcb trust add EMAIL --confirm FINGERPRINT` (or Add in pcb-ui's confirmation dialog) pins the fetched key, and only when its fingerprint matches the one you confirmed; a wrong fingerprint, or a key rotated between the lookup and the confirm, pins nothing and says so — a mistake fails safe.
- A part unsigned or not verifying is still refused, and so is any author neither yours nor trusted: trusting a member widens whose parts pcb may re-sign, never what it accepts as genuine.

## Brute-force limits

| What | Limit |
|---|---|
| wrong CalDAV passwords | five from one IP in a minute are refused until the minute ends; one limiter shared by all accounts |
| bad MCP tokens | after five in a minute from one address (IPv6 per /64), 503 with a `Retry-After` |
| logins started by an agent | one a minute per session |
| automatic relogins | at most one per 60 s, and none before a login 429's `Retry-After` is over |

Behind Docker's userland proxy every client shares one IP: see [container](container.md#wrong-passwords-behind-the-userland-proxy).

## TLS certificates

A loopback listener serves plain HTTP; any other address serves TLS 1.2+ only. Without a certificate of your own, pcb generates a self-signed one (ECDSA P-256, 825 days) in `tls/` of the state directory (directory 0700, key 0600; files of another user are refused).

Check the fingerprint: `pcb serve`, `pcb doctor` and `pcb client show` print its SHA-256 fingerprint. Thunderbird shows a certificate exception dialog on first use: confirm it only when its fingerprint is the printed one, and again after a replacement (`pcb serve` logs the old and the new fingerprint).

Full rules (renewal, hostnames, your own certificate): [Thunderbird](thunderbird.md#tls-and-the-certificate). For agents: [agents](agents.md#tls-or-an-ssh-tunnel).

## Email sent for your answers

pcb sends email in two cases only, each behind a switch of the account that is off by default: your answers to invitations, here, and [the guests of your own meetings](#email-to-the-guests-of-your-meetings). With the **answers** switch on (`pcb account answers on`), it emails the organizer of an invitation when you answer it from a calendar app or through an agent. The email leaves from your Proton address that was invited, at most 20 an hour for each account. pcb keeps that count in memory only, so restarting it starts the count again from zero.

- **Encryption.** pcb asks Proton for the organizer's keys, as Proton Mail does: the email is end-to-end encrypted to a Proton address, or to another address Proton knows a key for. Otherwise it leaves unencrypted, as a reply from Proton's apps would.
- **Your Proton contacts are not read.** A key you pinned for an organizer there, or an "encrypt" or "sign" setting, is not applied: a reply Proton Mail would have encrypted with such a key can leave unencrypted.
- **Proton Mail's "sign external messages" setting is not read** either.
- **An invitation sent to an alias** is answered through SimpleLogin: the email goes from the Proton address that received the invitation to the address SimpleLogin gave for the reply, and SimpleLogin passes it on as the alias. pcb asks Proton for the keys of that address, not the organizer's: with one the email is encrypted to SimpleLogin's address, never end to end to the organizer, even one at Proton; without one it leaves unencrypted, and SimpleLogin can read it. pcb leaves your display name out, and sends nothing when the subject, the text or the calendar file holds one of the account's addresses. The event's identifier (UID), the organizer's address and the alias are left out of that check, as every answer repeats them. It does not know other spellings of your addresses, such as `name+tag@` or the same name on another Proton domain, nor an address you add to the account while pcb runs: restart pcb after adding one.
- **Your mailbox.** To send your answers, pcb reads no message but the reply it wrote itself, to learn whether it left. The one change it makes besides sending is deleting its own draft when that draft was not sent, or when the answer is given up before it was (you turned the switch off, or the organizer changed the event). A draft Proton may still be sending is left alone for 15 minutes. The sent reply stays in your Sent folder.
- **Each answer is sent once.** pcb writes down every step of an answer, sealed, in the account's `answers.sealed` before taking it, and never sends an email that may already have left. `pcb serve` finishes after a restart what was left unfinished, from these steps: an email not sent yet leaves then, one that may have left is only looked up. This does not hold if you restore an older copy of `answers.sealed` (a backup of the state directory, a snapshot): pcb then no longer knows what it sent since.
- The log never names the organizer or the event.

## Email to the guests of your meetings

pcb can invite the guests of the meetings you organize, and tell them of your changes, when you save the meeting in a calendar app. This is built but has no command or button yet: until it has one, pcb sends none of these emails.

- **Who gets one.** The guests of the meeting and those you take off it, when something they see changes, and nobody else. The email leaves from the Proton address of the calendar the meeting is in. A guest your calendar app says it emails itself gets none from pcb.
- **What it carries.** The title, the time, the place, the description, the video call link, the event's link and how the meeting repeats; your address and display name; the guests' names, addresses and answers. All of it is in the attached calendar file, the main lines in the text too. Guests told the same thing share one email, so they see each other's addresses. A cancellation to somebody you take off names only those taken off with them. Your reminders and your calendar app's own lines are left out.
- **Encryption.** As for [your answers](#email-sent-for-your-answers), guest by guest: end to end to a Proton address, or to another address Proton knows a key for; unencrypted to the others. The subject, with the title and the start, is never end-to-end encrypted: Proton can read it, even for a Proton guest. Your Proton contacts and Proton Mail's "sign external messages" setting are not read.
- **The event's key.** No email carries it. A guest with a Proton account gets it through Proton, encrypted to their own key, as when you invite them in Proton's web app: that is how the meeting opens in their calendar. No other guest gets it.
- **How many.** At most 30 emails an hour and 300 recipients a day for each account. Restarting pcb does not start these counts again.
- **Each email leaves once.** pcb writes down every step, sealed, before taking it, and never sends again an email that may have left. As for your answers, this does not hold if you restore an older copy of the file.
- **Your mailbox.** For these emails, pcb reads no message but those it wrote, to learn whether they left, and deletes its own draft when it was not sent. A few unsent drafts can stay in your Drafts, when Proton does not say whether it made one or does not delete it. The emails sent stay in your Sent folder.
- **The log** gives neither the guests' addresses nor the meeting's title.

pcb keeps what it needs to finish in the account's `invites.sealed`, sealed as the session is:

| What | Until |
|---|---|
| a change being sent: the emails, their guests' addresses, the meeting and the guests' answers | it is finished; if pcb stops trying, until nobody is left who was told something else than your calendar says or, if no email left, until the meeting next changes, or the meeting is over |
| a guest who was not told, or not invited: address, meeting title | they are told or no longer on the meeting, you change it in Proton's web app, or it is over |
| the last version number told of a meeting or of a date, without title or address | the meeting is over |
| when each email left and to how many | a day |

For a meeting that repeats without end, "over" means a year after the change; a guest who was not told stays until one of the other cases in their line. Turning the switch off forgets the guests not told and the changes pcb stopped trying to finish; `pcb logout` deletes the file. The titles and the guests' addresses are also in the activity: the last 100 entries, sealed in `answers.sealed`, until `pcb logout`.

## Email read for your aliases

pcb reads email you received in one case only: with an account's **aliases** switch on (`pcb account aliases on`, off by default), it looks for the invitations SimpleLogin forwards from your aliases ([what it does with them](thunderbird.md#invitations-sent-to-a-simplelogin-alias)).

- **What it looks at.** pcb asks Proton for the list of the emails with attachments received since the last time (30 days back the first time), outside Spam and Trash. That list gives pcb the sender and the subject of every one of them, whoever sent it. pcb keeps those that Proton itself marks as coming from SimpleLogin and that have a calendar file. Of the others it logs nothing and keeps nothing but the time up to which it has read the list.
- **What it opens.** Of the emails kept, the header and the calendar file (at most 1 MiB), which it decrypts. The body comes with them, encrypted, and pcb never decrypts it. It marks, moves and deletes nothing in your mailbox.
- **What it keeps.** In the account's `aliases.sealed`, sealed as the session is: for each event, the alias, the address to reply to, the organizer, the sender, the times and the content of dates changed on their own. While the switch is on, an event's entry goes 30 days after its last date; that of a series without an end stays. Turning the switch off keeps the file, so that pcb can go on from there later; `pcb logout` deletes it. The titles and the organizers' addresses are also in the activity, which shows them to you: the last 100 entries, sealed in `answers.sealed`, until `pcb logout`. They are never logged.
- **Who can add an event.** Anyone who knows an alias, as anyone who knows your Proton address can. An email Proton flags as phishing or as failing the sender's DMARC check is left out, and so is one SimpleLogin marks as possible phishing.
- **Who can change one.** Only an email from the organizer's own address or, until the first one from there arrives, from the address that first sent the invitation to the alias.
- **Accepted limit: the first sender.** pcb does not check that this first sender is the organizer, as shared calendars and booking tools send from another address. So another guest can take that place: it takes the event's file, the alias, and an email that arrives before the organizer's own. Until an email about the event arrives from the organizer's own address, that guest can change or cancel the event, and your answers go to them. From that email on, pcb trusts the organizer's address alone and sends your answers to the address SimpleLogin gives with the organizer's emails; until one comes with such an address, it refuses to answer (`pcb:alias-no-reply`). An answer you gave before that email went to that guest, not to the organizer, and giving the same one again sends nothing while your calendar still holds it. To tell the organizer, give another answer, then yours again (each is sent), or answer from the organizer's email, with a link in it if there is one.
- **Accepted limit: forged senders.** pcb relies on those checks by Proton and SimpleLogin to know who sent an email. When the organizer's domain publishes no DMARC policy, a forged change cannot be told from a real one: someone who knows the event and the alias could move or cancel it in your calendar, or have your answers sent to another address.

## The update check

`pcb-ui` and `pcb doctor` ask github.com once a day whether a newer stable release exists; `pcb version --check` asks when you run it. pcb never downloads nor installs anything.

| | |
|---|---|
| What is sent | One request to `https://github.com/Barben360/proton-calendar-bridge/releases/latest`, with `User-Agent: pcb`: no version, no system, no cookie. GitHub sees your IP address, as for any visit. |
| What is read | Only where that page redirects (the newest stable release's tag). Pre-releases are never offered. |
| When | At most once a day: the answer is kept in `update.json` in the state directory. A build that is not a release (`dev`, a git describe) never asks. |
| Turn it off | `pcb update-check off`, or Settings, "Check for updates" in `pcb-ui`; `PCB_UPDATE_CHECK=off` in the environment for one process. `pcb version --check` still asks: it is an explicit request. |
| A failed check | Says nothing: no alert, no change to the tray or to an exit code. |

## Crash reports

When pcb crashes, or hits an error that points to a bug in pcb, it keeps a report on disk and offers it to you. Nothing is sent until you say yes (or choose "always"). The report lets the author fix the bug.

| | |
|---|---|
| What is kept | A fatal crash of `pcb` or `pcb-ui` (a panic or a Go runtime error), an unexpected error that pcb cannot classify, a panic in a CalDAV, MCP or control socket request handler, and a panic pcb recovers from in a command, an account's sync loop or the daemon. Not kept: Proton being down, rate limits, network errors, wrong credentials, usage errors. A build without a crash report address (one built from source, a dev build) keeps nothing. |
| What a report holds | Only fields pcb picks, one by one: a random event id and the time of the failure; the release (`pcb@vX.Y.Z`) and the environment (`production`); the operating system name, the CPU architecture and the Go version; which binary (`pcb` or `pcb-ui`), which command (`pcb serve`, never its arguments) and how pcb was installed (container, script, installer or other); the kind of failure (a panic, a Go runtime error, or the Go types of an unexpected error) and where it was caught (a crash, a request handler, a panic pcb recovered from, an error); the frames of the crashing goroutine: every function in it, pcb's, Go's runtime and standard library, and the libraries pcb uses, each with its file (relative to its module or to Go) and line; a fingerprint that groups repeats (the kind, the type and up to 5 of pcb's function names); and how many times it repeated. The text of a panic or error is dropped and replaced by `(text removed)`: it only stays when it is a message of Go's runtime (`index out of range`, `nil pointer dereference`). |
| On your machine meanwhile | While a `pcb` or `pcb-ui` process runs, Go's runtime writes a crash's full traceback to a file in `reports/` of the state directory (mode 0600). It can hold the panic text, argument words and the paths of your machine. The next start of any pcb process turns it into the stripped report and deletes it; under the mode `never` it deletes it and keeps no report. A process started with the mode `never` (or `PCB_CRASH_REPORTS=never`) writes no such file. A process already running when you choose `never` keeps its file until it exits; if it crashes, the next start of any pcb process deletes the file. |
| What a report never holds | Calendar events, account or calendar names, addresses, Proton IDs, tokens, passwords, your user name, the machine's name, any path of your machine, environment variables, arguments. |
| Where it goes | `https://errors.bbarrois.tech`, the author's own error tracker (Bugsink). Nowhere else. The server sees your IP address, as for any visit; it is configured not to record it. |
| When | After you answered "Send" or "Always send" in `pcb-ui`, or ran `pcb crash-reports send`, or with the mode `always`. In `always`, `pcb serve` and `pcb-ui` send in the background: at start, when they save a report themselves, and every hour (for a report another pcb process saved); a short command (`pcb status`, a health check, a cron `pcb sync`) never sends. |
| See it | `pcb crash-reports show` prints exactly what would be sent (the saved report is that very text); "Show report" in `pcb-ui`. |
| Turn it off | `pcb crash-reports never`: no report and no crash file is kept, and those waiting are deleted. `PCB_CRASH_REPORTS=never` does it for one process (`always` forces sending the same way). Back to asking: `pcb crash-reports ask`. |
| Delete | `pcb crash-reports discard`, or "Don't send" in `pcb-ui`. |
| Limits | At most 10 reports are sent a day per install, at most 20 wait (the oldest goes first), and a report that failed 3 sends is dropped. A server's "slow down" (`Retry-After`) is honoured. The same cause is kept once a day. A failed send says nothing outside `pcb crash-reports send`. |

The modes, kept in `reports.json` in the state directory (the reports wait in its `reports/` folder, with lock files beside them):
- `ask` (the default): reports wait for your answer. `pcb-ui` asks in a dialog at start, or in a panel when a report is saved while it runs. Closing the dialog changes nothing: it asks again at the next start.
- `always`: reports are sent as they come. Choose it in the dialog, with "Send crash reports" in Settings, or `pcb crash-reports always`.
- `never`: nothing is kept.

A command that is not `pcb crash-reports` never asks. While reports wait in `ask` mode, `pcb doctor` shows a warning on its `crash reports` line, `pcb serve` logs `crash reports waiting: pcb crash-reports show` at start, and a command you run in a terminal (without `--json`) prints `pcb kept a crash report: pcb crash-reports show` on stderr, at most once a day. A pcb run as root refuses to keep reports in another user's state directory, like its other files.

## What never leaves pcb

- Secrets never go in argv, logs or errors.
- Logs carry IDs only. A refused write is logged with its code, calendar, href and reason, never the event's content. A recovered crash logs its Go stack (function names, file lines, raw argument words, never string contents), its Go type and, for a Go runtime error, its message.
- The MCP audit line never has a title, a description, a link or a secret ([agents](agents.md#audit)).
- Crash reports carry none of that either, and leave only after you agree ([crash reports](#crash-reports)).
