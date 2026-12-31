# Desktop app

How to use `pcb-ui`, the desktop app for Linux, Windows and macOS: the tray icon, the window, adding an account, starting at login, its logs, and removing it.

An account, with its adapters, Proton's invitation setting, its trusted members, the CalDAV connection to copy into Thunderbird, and its calendars:

<p align="center">
<img alt="pcb-ui showing an account: its adapters, Proton's invitation setting, the aliases and answers switches and the recent activity, its trusted members with their key fingerprints, its CalDAV connection and its calendars" src="assets/ui/account-light.png#gh-light-mode-only" width="720">
<img alt="pcb-ui showing an account: its adapters, Proton's invitation setting, the aliases and answers switches and the recent activity, its trusted members with their key fingerprints, its CalDAV connection and its calendars" src="assets/ui/account-dark.png#gh-dark-mode-only" width="720">
</p>

A long sync, such as the daily full listing after the computer was off: a bar and what the pass does, under the account's name:

<p align="center">
<img alt="pcb-ui during a full sync: a progress bar at 40% and the line Full sync (last one 32 h ago), Team (1/2), 412 of 1030 events, 1 min 12 s" src="assets/ui/syncing-light.png#gh-light-mode-only" width="720">
<img alt="pcb-ui during a full sync: a progress bar at 40% and the line Full sync (last one 32 h ago), Team (1/2), 412 of 1030 events, 1 min 12 s" src="assets/ui/syncing-dark.png#gh-dark-mode-only" width="720">
</p>

Adding an account: the address and password first, then a 2FA code, the mailbox password of a two-password account, or a CAPTCHA when Proton asks for one:

<p align="center">
<img alt="pcb-ui's add-account wizard: address and Proton password" src="assets/ui/add-account-light.png#gh-light-mode-only" width="720">
<img alt="pcb-ui's add-account wizard: address and Proton password" src="assets/ui/add-account-dark.png#gh-dark-mode-only" width="720">
</p>

After a crash, `pcb-ui` asks whether to send the report that pcb kept (nothing is sent before you answer):

<p align="center">
<img alt="pcb-ui's crash report dialog: Show report, Send, Always send, Don't send" src="assets/ui/crash-report-light.png#gh-light-mode-only" width="720">
<img alt="pcb-ui's crash report dialog: Show report, Send, Always send, Don't send" src="assets/ui/crash-report-dark.png#gh-dark-mode-only" width="720">
</p>

The settings, behind the gear:

<p align="center">
<img alt="pcb-ui's Settings: start at login, check for updates, send crash reports, legacy MCP clients and the log level, then the bridge's actions and its listener" src="assets/ui/settings-light.png#gh-light-mode-only" width="720">
<img alt="pcb-ui's Settings: start at login, check for updates, send crash reports, legacy MCP clients and the log level, then the bridge's actions and its listener" src="assets/ui/settings-dark.png#gh-dark-mode-only" width="720">
</p>

The window follows your desktop's light or dark theme.

`pcb-ui` is the desktop face of the same bridge, in the spirit of Proton Mail Bridge. It is a separate binary that runs the daemon itself: no `pcb serve` is needed, and `pcb status`, `pcb client show` and Thunderbird work the same while it runs.

It runs on Linux (X11 and Wayland with a StatusNotifierItem tray) on Windows 10 and 11 ([On Windows](#on-windows)) and on macOS 13 and later ([On macOS](#on-macos)). `pcb` itself stays one static binary with no GUI dependency. Building it: [install](install.md#build-from-a-clone).

## Start it

```sh
pcb-ui                       # the window and the tray icon
pcb-ui --background          # tray only (waits up to 15 s for the tray, then opens the window if none answers)
```

After `make install-ui` it is also in your applications menu. On Windows the installer puts a `pcb-ui` shortcut in the Start menu. On macOS it is an app: open `pcb-ui` from `~/Applications` or Spotlight.

## What it shows

| Part | What it does |
|---|---|
| Tray icon | Three states: ok, syncing, needs attention. Its menu has Quit. |
| Sync progress | A pass that runs longer than 2 s shows under the account's name and alerts: a bar and what the pass does, for example `Full sync (last one 32 h ago) · Personal (1/4) · 412 of 1030 events · 1 min 12 s`. The bar fills as the events of the full listings come in. It moves back and forth instead when there is nothing to measure: a calendar never synced is still to be listed, or the pass only checks for changes. A pass that lists calendars shows the account as `syncing…` in the list and the tray; one that only checks for changes does not. Each calendar is listed in full again once a day, so the first pass after the computer was off for more than a day takes a while. |
| Window | Your Proton accounts. Per account: the CalDAV switch, the MCP selector (Off, Read-only or Read-write: what AI agents may do with the account, with the Claude Code command to copy under it), Proton's own "add invitations to the calendar" setting, shown read only (`On (Proton)`, `Off (Proton)` or `Unknown` until a sync reads it; pcb never changes it: it is set in Proton Mail's settings) with, under it, the "Add invitations sent to my SimpleLogin aliases" switch (off by default; the same setting as `pcb account aliases`: [what it does](thunderbird.md#invitations-sent-to-a-simplelogin-alias); it cannot be turned on while signed out or while Proton does not let pcb read email for the account, and its sub-line says why; once on, it can always be turned off), the "Answer invitations from my calendar apps" switch (off by default; turning it on asks nothing more; its sub-line says the replies leave from the address you were invited on, usually the account's; it is disabled, with its reason, while signed out or while Proton does not let pcb send email for the account; with the switch on, it stays usable so you can turn it off), a RECENT ACTIVITY box (the last 10 entries, newest first: your answers, and what pcb did with the invitations sent to your aliases, each as `today 09:12  <what happened>`, `Mon 14:03` within the week, else `9 Dec` (`9 Dec 2025` for another year), in your time zone; it shows while the answers switch is on or entries exist, for an account whose session expired or that waits on a CAPTCHA too (signing out deletes the activity), and says "No answers yet." only when the log was read and is empty (it shows nothing when the log cannot be read), and no entry has a button: pcb-ui never acts on an event), a TRUSTED MEMBERS box (the members of calendars shared with you whose events pcb may edit — a meeting they organised with attendees stays an invitation: each member with the fingerprint of their key in full, to check with them, with Copy and a Remove button; the form under the list adds a member from their email and either the path of their armored public key or a Fetch button that fetches the key from Proton's key server and asks in a confirmation dialog (the fingerprint, to check with the member) with Add and Cancel — Add pins the fetched key; the confirmation after an add repeats the fingerprint to check, the same list as `pcb trust` ([what it does](thunderbird.md#trusted-members-of-shared-calendars)); a change takes effect at the next sign-in; the box says "No trusted members." only when the list was read and is empty, and says it cannot be read rather than showing none), Sign out, which tells you of any unfinished answers to invitations it dropped (those that may have been emailed, those Proton does not hold yet, those dropped before any email left), its calendars (each with a dot of its Proton colour, and a `read-only` tag when pcb cannot write to it: hover the info icon next to the tag for the reason), and the connection to copy into Thunderbird (URL and username, each with Copy, and the password hidden behind Show and Copy). |
| Add-account wizard | Password, 2FA code, mailbox password, CAPTCHA. |
| Notifications | A desktop notification when an account needs you, and one when a newer release is out. The answers' alerts (`answer-outcome-unknown`, `answer-not-recorded`, `mail-scope-missing`) and the aliases' (`alias-mail-unread`) notify too: once per account and code, so a second unfinished answer while the first one's alert stands adds no notification (the window lists each). On Linux the text of a notification is escaped when the server renders markup, so an event title written by someone else cannot add formatting or links to it. A successful answer sends none. |
| Update available | A panel at the top of the window when a newer stable release exists: "Open release page", "Copy update command" (the `install.sh` line, with the flags of this install), and "Later", which hides it for 48 hours. It comes back after, for the same version too: a fix only protects those who install it. The tray menu shows "Update available: vX.Y.Z" above "Open pcb" as long as one exists. The tray icon does not change. ([security](security.md#the-update-check)) |
| Crash report | After a crash or an unexpected error, a dialog at the next start ("pcb stopped unexpectedly", or "pcb ran into an unexpected error" when it was an error only) and, when a report is saved while `pcb-ui` runs, a panel at the top of the window in the style of the update panel. Both have "Show report" (the exact text that would be sent, read-only), "Send", "Always send" and "Don't send" (deletes it). Closing the dialog changes nothing: it asks again at the next start. Started with `--background`, the dialog waits until the window first opens. No report is sent before you answer. ([security](security.md#crash-reports)) |
| Settings | "Start at login", "Check for updates", "Send crash reports" (on is `always`, off is `ask`; `never` is `pcb crash-reports never`; disabled, marked "set by PCB_CRASH_REPORTS", while that variable sets the mode), "Legacy MCP clients" (off by default; the same setting as `pcb mcp legacy`: [what it does](agents.md#results)), "Open config.toml", "Restart bridge", the log level. |

Closing the window hides it; Quit in the tray menu stops the bridge. Without a tray, see [No tray icon on GNOME](#no-tray-icon-on-gnome) below: closing the window then quits `pcb-ui` started by hand, and only hides it when started with `--background`.

## Add an account

Open the add-account wizard from the window and type the address, the password, then the 2FA code, and solve the CAPTCHA when Proton asks for one. An AI agent that starts a login opens the same wizard with the address filled in ([agents](agents.md#log-in-from-an-agent)).

An account in Proton's two-password mode gets one more screen after the 2FA code, "Mailbox password":
- Type the second password (the one that decrypts your data), then press Unlock or Enter.
- A wrong one shows an error with the tries left and stays on that screen, with no new Proton login; the third wrong one cancels the login.
- Every field of the wizard has a label, the first one has the focus and Enter submits.
- A login waiting for you (2FA code, mailbox password, CAPTCHA, or a Sign in in progress) is not dropped by accident: the Settings gear, another account or the + ask "Abandon this login?" first, and closing the window only hides it, leaving the login where it was. The wizard's own Cancel button cancels at once, even while a call to Proton hangs.
- The account list shows `needs mailbox password` while the login waits.

<img alt="pcb-ui's mailbox password screen" src="assets/ui/mailbox-password-light.png#gh-light-mode-only" width="720">
<img alt="pcb-ui's mailbox password screen" src="assets/ui/mailbox-password-dark.png#gh-dark-mode-only" width="720">

The window then shows the account's connection details. Copy them into Thunderbird as in [Thunderbird](thunderbird.md#connect-thunderbird).

## Connect an AI agent

`pcb-ui` has no port for agents to set. The agent starts `pcb mcp`, the command-line binary, which hands the session to the running `pcb-ui`. So `pcb` must be installed next to `pcb-ui`: the release installer puts both (on Windows, the MSI with `pcb (command line)` ticked, or the zip), while from a clone `make install-ui` alone does not (run `make install install-ui`).

For Claude Code:

```sh
claude mcp add --scope user pcb -- pcb mcp                         # read, create, edit, delete (the default)
claude mcp add --scope user pcb -- pcb mcp --profile read-only     # read only
```

`--scope user` makes it available in every Claude Code session, not only in the directory you ran the command in ([scopes](agents.md#set-up-claude-code)). Give the absolute path of `pcb` (`~/.local/bin/pcb`) when the agent's `PATH` lacks it.

The MCP selector in the window is not a server switch: it says what any agent may do with that account. The agent's profile says what that agent may do. Both apply, and the stricter wins: on Read-write, an agent added with the first command edits and one added with `--profile read-only` only reads; on Read-only, every agent only reads ([the two settings](agents.md#two-settings-the-stricter-wins)). Under the selector, the window shows the first command with a Copy button, and what agents may do with the setting chosen.

An agent on another machine uses the remote `/mcp` with a token: turn it on in `config.toml` (Settings, "Open config.toml", then "Restart bridge") and create the token with `pcb mcp token add` ([remote](agents.md#from-another-machine-remote-with-a-token)).

## No tray icon on GNOME

GNOME shows no tray icon unless the AppIndicator extension (AppIndicator and KStatusNotifierItem Support) is installed and enabled.

With `--background` (the autostart), `pcb-ui` first waits up to 15 seconds for the tray to register, as the AppIndicator extension or the Plasma panel often starts after it. Without a tray, `pcb-ui` opens its window and says so once. Started by hand, closing that window quits `pcb-ui`, since nothing could bring it back; with `--background` (the autostart), closing it only hides it, so the bridge keeps running, and running `pcb-ui` again shows the window; to stop it, end the `pcb-ui` process (`pkill pcb-ui`) or log out. If the tray registers later, restart `pcb-ui`. Closing the window to quit while a login waits for you (2FA code, CAPTCHA) asks "Abandon this login?" first.

## One server per state directory

`pcb-ui` and `pcb serve` (the systemd service, the container) cannot both serve one state.

| You start `pcb-ui` while | It does |
|---|---|
| another `pcb-ui` runs | shows the first one's window, then exits |
| `pcb serve` or the service runs | says so in a dialog and exits 20. Run `pcb service stop` first when pcb is installed as a service. |
| an agent session (`pcb mcp`) holds the state | refuses, saying an agent session holds the state: end it first ([agents](agents.md#on-this-machine-stdio)) |

`pcb doctor` warns when the desktop entry and the service are both installed.

## Start at login

Settings, "Start at login" writes `~/.config/autostart/pcb-ui.desktop` (`$XDG_CONFIG_HOME/autostart`) with the absolute path and `--background`. Switching it off deletes that file. On Windows it writes a registry value instead, the one the installer's "Start at login" box writes too ([below](#on-windows)), and on macOS a LaunchAgent ([below](#on-macos)). The switch shows "on" only when the entry starts this executable: after the program moved (or a switch from the zip to the MSI) a stale entry shows "off", and switching it on rewrites it.

## On Windows

`pcb-ui.exe`, from the installer or the release zip ([install](install.md#windows)), runs the same bridge on Windows 10 (1809 or later) and 11.

| | On Windows |
|---|---|
| Tray | Always there, in the notification area (it may sit under the arrow of hidden icons). Its menu has Quit. |
| Start at login | Settings, "Start at login" writes the value `pcb-ui` under `HKEY_CURRENT_USER\Software\Microsoft\Windows\CurrentVersion\Run`, holding the absolute path of `pcb-ui.exe` and `--background`. Switching it off deletes the value. The installer's "Start at login" box writes the same value, so the switch shows it and turns it off; a repair of the installation does not turn it back on, and an upgrade keeps it as the switch left it. Moving the zip's folder breaks it: switch it off and on again from the new place. |
| Update available | The same panel and tray line, without "Copy update command": the release page has the installer and the zip. The notification of a new release only informs (Windows reports no click). |
| Notifications | Windows notifications. With the installer, its Start-menu shortcut names `pcb-ui` to Windows, so they show `pcb-ui`'s name and icon (checked live). Started from the zip, without that shortcut, they are best effort: some Windows builds may not show them. The tray icon's attention state carries the same news. Each one's title names the account and its text says what happened and the fix. A click on it is not reported: open the window from the tray. |
| Sign out, shutdown | `pcb-ui` gets up to 2 seconds to stop cleanly; what is cut short is recovered at the next start. |
| `pcb-ui.exe --version`, `--help` | Print to the terminal they are typed in, or to a redirected file. Started from Explorer, `pcb-ui` has no console window. |
| Open config.toml, logs | Open in the program Windows associates with them. `.toml` often has none: Windows then asks which app to open it with (Notepad will do). |
| Display | `pcb-ui` needs OpenGL 2.0. A virtual machine without 3D acceleration or a remote desktop session may lack it: `pcb-ui` then says so and exits ([troubleshooting](troubleshooting.md#pcb-ui-needs-opengl-20)). |

## On macOS

`pcb-ui.app` runs the same bridge on macOS 13 or later, from v0.10.0. It is new: it is built and tested on Macs in CI, and nobody has used it day to day yet. Only Thunderbird is the calendar app to try with it for now.

### Try it

1. Install: `curl -fsSL https://github.com/Barben360/proton-calendar-bridge/releases/latest/download/install.sh | sh`. It puts the app in `~/Applications` and `pcb` in `~/.local/bin`.
2. Open `pcb-ui` from `~/Applications` (or Spotlight). Its icon appears in the menu bar, and the window opens.
3. Add your Proton account in the window.
4. Connect Thunderbird with the URL and password the window shows ([Thunderbird](thunderbird.md)).
5. Settings, "Start at login", then log out and in: the icon should be back in the menu bar.

Something wrong, or everything right? Say so in an issue: https://github.com/Barben360/proton-calendar-bridge/issues. Give your macOS version, Apple silicon or Intel, what you did and what you saw, and the output of `pcb version` and `pcb doctor` (neither prints a password; read them before posting). The log is `~/.local/state/pcb/logs/pcb-ui.log`.

### What differs

| | On macOS |
|---|---|
| Menu bar | The tray icon is in the menu bar. Its menu has Quit. Closing the window leaves the bridge running, with its icon in the menu bar and in the Dock; opening the app again, or a click on the Dock icon, shows the window. |
| Start at login | Settings, "Start at login" writes `~/Library/LaunchAgents/io.github.barben360.pcb-ui.plist`, which opens the app in the menu bar at each login. macOS may announce a new background item. Switching it off deletes the file. Moving the app breaks it: switch it off and on again from the new place. |
| Files | The configuration is in `~/.config/pcb` and the state in `~/.local/state/pcb`, as on Linux. |
| Sealing key | In the login keychain ([security](security.md#on-macos-the-keychain)). |
| Update available | "Copy update command" gives the install line, which replaces the app. Quit `pcb-ui` first, and open it again after. |
| Notifications | macOS asks once whether `pcb-ui` may send them. |
| Service | None: `pcb install` and `pcb service` refuse. `pcb serve` runs in a terminal. |

## Edit the configuration

Settings, "Open config.toml" opens the file, made empty first when there is none (every setting then keeps its default); press "Restart bridge" afterwards. An error in the file stops the bridge:

- the window says `bridge stopped: <error>`;
- the tray shows attention;
- the account actions refuse until a Restart succeeds.

Fix the file and press "Restart bridge" again.

## The keyring

On a desktop session whose keyring (GNOME Keyring, KWallet, or the login keychain on macOS) is unlocked, a new state keeps its sealing key in the keyring rather than in a key file. Check that the login keyring is unlocked (Seahorse, Passwords, Login) before the first start. A locked keyring makes the account wait with the alert `keyring-locked` until you unlock it. Details: [security](security.md#the-desktop-keyring-secret-service).

## Logs

`<state>/logs/pcb-ui.log` (on Windows `%LOCALAPPDATA%\pcb\logs\pcb-ui.log`, on macOS `~/.local/state/pcb/logs/pcb-ui.log`), rotated at 10 MiB to `pcb-ui.log.1` (one rotation).

The log level in Settings lasts until the bridge restarts; set `[log] level` in `config.toml` to keep it.

## Remove it

Quit `pcb-ui`, then:

```sh
pcb uninstall --delete-data --plan   # see what it would do
pcb uninstall --delete-data          # it asks; or --yes
```

With no service installed, it logs out and deletes:

- the config and state directories this shell resolves (only directories named `pcb`);
- the state's `pcb sealing key` keyring item;
- `~/.config/autostart/pcb-ui.desktop` (on macOS the LaunchAgent).

It refuses (exit 20, naming it) while `pcb-ui`, `pcb serve` or an agent session serves that state. The binary and desktop entry under `$(PREFIX)` stay; remove them by hand. On Windows (the installer's Settings, Apps entry, or the zip's folder): [install](install.md#remove-it-from-windows).

Why it works this way: [a separate desktop binary that runs the daemon in process](../spec/decisions/0015-pcb-ui.md).
