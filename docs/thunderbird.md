# Thunderbird

How to serve your Proton calendars to Thunderbird (or another CalDAV client, such as a phone): connecting, CalDAV app passwords, several accounts, what happens to your edits, and the listener's settings.

## Serve and connect

```sh
pcb login                    # a login with no client yet also creates the CalDAV client "default"
pcb serve                    # prints the URL to enter per account, e.g. "Thunderbird URL (alice@proton.me): http://localhost:1080/dav/1a2b3c4d/"
pcb client show              # in another terminal: URL, username, password and, over TLS, the fingerprint
```

With the [service](service.md), the [container](container.md) or the [desktop app](desktop.md), pcb already serves: skip `pcb serve`.

### Connect Thunderbird

In Thunderbird: New Calendar, On the Network, then:

| Field | Value |
|---|---|
| Format | CalDAV |
| Location | the URL of `pcb client show`: `/dav/<local-id>/`, one per account |
| Username | the one `pcb client show` prints: the account's address (any username is accepted) |
| Password | the one `pcb client show` prints |
| Offline support | checked (the default in the New Calendar dialog). See [why](#when-thunderbird-disables-a-calendar). |

Over TLS, Thunderbird shows a certificate exception dialog on first use: confirm it only when its SHA-256 fingerprint is the one pcb printed ([the certificate](#tls-and-the-certificate)).

How it was tested: Thunderbird was run live against the bridge on 2026-11-13 ([status](status.md)).

## CalDAV app passwords

CalDAV clients sign in with an app password, not your Proton one.

```sh
pcb client show [NAME] [--reveal]   # URL, username, password and TLS fingerprint of a client
pcb client add NAME                 # another app password, one per device; works logged out
pcb client rotate NAME              # a new password; the old one stops working at once
pcb client list                     # the clients, never their passwords
pcb client remove NAME|ID           # its password stops working at once, even for a running pcb serve
```

- A `pcb login` that completes while no client exists creates one named `default` (also after you removed them all: a new password).
- `pcb client show` prints it again whenever you need it, as Proton Mail Bridge shows its bridge password. `NAME` defaults to `default`, else the only client; with several clients and none named `default` it exits 10.
- `show` prints `URL:` (the account's own, `.../dav/<local-id>/`), `Username:` (the account's Proton address; any username is accepted), `Password:` and, over TLS, the certificate's SHA-256 fingerprint.
- `--json` leaves the password out unless you add `--reveal`.
- Each device can have its own password (`pcb client add`), each separately revocable.
- Clients created by a version from before passwords could be shown again keep only their hash: `show` says so and names `pcb client rotate NAME`.
- Without a running daemon, `pcb client show` builds the URL from `config.toml`, so it ignores a `pcb serve --listen` override; with one running it prints the daemon's own listener.
- `pcb logout` keeps the clients and the key; `pcb uninstall --delete-data` removes them.
- Five wrong passwords from one IP in a minute are refused until the minute ends.

How the passwords are stored: [security](security.md#caldav-passwords). Why they can be shown again: [viewable CalDAV credentials](../spec/decisions/0013-viewable-caldav-credentials.md).

## What `pcb serve` does

```sh
pcb serve [--listen HOST:PORT] [--wait-for-login] [--log-level LEVEL]
```

It runs the sync loop, the CalDAV listener and the control socket until Ctrl-C, and serves the cache, with writes.

**Sync cadence.** A pass every 30 s; every 5 min once nobody has used the bridge for 35 minutes; and at once when a client asks again.

**Stopping.** SIGINT or SIGTERM: requests in flight get 5 s, then exit 0. A second signal exits 20.

**When it refuses to start or stops.**

| Situation | Plain `pcb serve` |
|---|---|
| logged out | refuses to start, exit 10 (`pcb login`) |
| `pcb sync` runs | refuses, exit 20 |
| another `pcb serve` runs | refuses, exit 20: `pcb is already serving (pid N, kind K)`, K being `serve`, `ui` or `mcp` |
| Proton needs you again | stops, exit 10 |
| every account has stopped | stops, with the first one's exit code |

### Keep serving while logged out: `--wait-for-login`

With `--wait-for-login` (what the service and the image run), `pcb serve` keeps listening instead:

- with no account, it waits for the first login. No CalDAV client exists before one, so CalDAV answers 401;
- an account waiting for a login, from any process, has its CalDAV answer 503 with `Retry-After: 30` until the login completes (again whenever Proton ends the session), with no restart;
- it never stops for an account.

### Logs

Logs go to stderr, IDs only. `--log-level debug` (or `[log] level` in `config.toml`) adds what a write normalised.

## Several accounts

`pcb login` with another username adds an account to the same process: one CalDAV listener, one control socket, one URL per account.

- Each account has its own CalDAV passwords, its own cache and its own sync loop, so one account's CAPTCHA, damaged cache or expired session never stops another's.
- A stopped account shows an `account-stopped` alert, answers 503, and starts again with `pcb account restart` or a login.
- Use the per-account URL in Thunderbird. The older URL (`/`, `/dav/calendars/me/...`) still works, the password alone choosing the account, so an upgraded install keeps syncing with no change.
- Two accounts in one Thunderbird profile have distinct realms (`pcb <local-id>`) and paths, and Thunderbird keeps their passwords apart: it saves one password per URL and, after `pcb client rotate`, asks for each one again (checked with Thunderbird 153). Its password prompt names only `http://localhost`, so check which calendar is refreshing before you type; tick *Use Password Manager to remember this password*, unticked by default, or it asks again after a restart.
- Wrong passwords count against one limiter shared by all accounts.

Per-account switches: `pcb account caldav off` refuses an account's CalDAV clients ([commands](commands.md)).

## Status, counters and alerts

```sh
pcb status
```

With `pcb serve` running, `pcb status` shows its live state: the listener, each calendar's sync and write gate (with its reason), the render counters and the alerts. It exits 0 whatever the alerts.

**Render counters.** After each sync pass, while any of these holds, `pcb serve` logs a `render counters` line (counts and calendar IDs), and once more when they change:

- an event is served as a placeholder (it could not be decrypted);
- an event is marked `X-PCB-INTEGRITY:unverified` (a signature did not verify);
- a duplicate master is left out;
- a calendar's keys fail.

`dropped_alarms` counts a malformed reminder left out of an event that is still served. A deleted event stops counting at once.

**Alerts**, each shown with its fix:

`account-stopped`, `account-unreadable`, `needs-login`, `needs-captcha`, `human-verification`, `sync-stalled`, `calendar-keys-failed`, `write-gate-undecided`, `clients-file-unreadable`, `tls-certificate-expiring`, `tls-certificate-expired`.

The alerts about invitations (`answer-outcome-unknown`, `answer-not-recorded`, `mail-scope-missing`, `alias-mail-unread`) are in [troubleshooting](troubleshooting.md#index).

The keyring alerts `keyring-locked` and `keyring-unavailable` are in [security](security.md#the-desktop-keyring-secret-service); on Windows, `key-unavailable` (the sealing key cannot be unprotected in this session) is in [security](security.md#on-windows-dpapi).

## Writes from Thunderbird

Creating, editing, moving and deleting events, single occurrences included, go to Proton while pcb serves:

- each change is one Proton write call, read back before Thunderbird gets its answer;
- it is never retried once it may have reached Proton. The one exception: it is resent once when Proton answers 401 for an expired token before processing it, which refreshes the session.

### What Proton changes

Thunderbird shows what Proton stored, which can differ from what it sent. The full table is in the [property mapping](../spec/mapping.md).

| You set in Thunderbird | What Proton keeps |
|---|---|
| alarms | Proton device notifications (before or at the start, at most 10); others are dropped, and alarm-level properties such as Thunderbird's per-alarm acknowledgement are lost |
| email notifications | they stay Proton-side: Proton sends them, pcb does not show them to the client, and your edits keep them (set them in the Proton web app) |
| `STATUS:TENTATIVE` | dropped (Proton refuses it) |
| a colour | ignored (Proton's colour stays) |
| `DURATION` | becomes an end time |
| "monthly on the 2nd Tuesday", "every weekday" | written in Proton's equivalent form |
| unknown properties (Thunderbird's `X-MOZ-*` and others) | kept, encrypted (not on an invitation: see Invitations below) |
| changes to an existing attendee's `ROLE`, `CN`, `PARTSTAT` or `RSVP` | ignored, and still answered as saved (204): Proton keeps the attendee's stored line, so a participation status you change in Thunderbird shows its old value again at the next read. Change it in the Proton web app. The one exception is your own answer to an invitation ([below](#answering-invitations-from-thunderbird)). |

### Writes pcb refuses

Writes are refused (HTTP 403) when pcb cannot store them faithfully or safely:

- **Calendars you may not write:** holidays and subscribed calendars, calendars shared with you view-only or as free/busy, calendars whose key signature does not check out. `pcb calendar list` shows them `read_only`. A calendar shared with you with edit rights is written like your own, except the events another member wrote: those you can delete but not edit, unless you trust that member ([below](#trusted-members-of-shared-calendars)). An event another member organised with attendees is an invitation (see Invitations below): only your reminders on it change. With edit rights you can delete it, which removes it for everyone who sees that calendar.
- **Attendees:** adding or removing attendees, or an attendee on a new event. Sending invitations is not supported, and **pcb never notifies attendees** of your own events in v1: moving an occurrence of a meeting keeps its attendees but sends them nothing.
- **Invitations:** any change to an event someone else organises but its reminders and, with the answers switch on, your answer (see Invitations below), and deleting a single occurrence of it (`pcb:invitation`). The whole invitation can be deleted.
- **Recurrence rules Proton cannot hold:** hourly or finer, a count above 49, an end after 2037-12-31, `RDATE`, `EXRULE`, "this and all future occurrences" sent as one change, and the other forms in the recurrence section of the [property mapping](../spec/mapping.md).
- **A series whose start is not one of its own occurrences** (Proton would drop that start, Thunderbird show it): refused when a write creates one or changes the start or rule of an existing one; other edits pass. Put the start on one of the rule's days in that same edit, or delete the series and create it again.
- **Times:** floating times (no time zone), and time zones Go's database does not know.
- **Events pcb cannot rewrite safely:** one it cannot decrypt or verify, one written by another person you have not trusted, one whose key material changed since pcb first saw it.
- **Per-user data pcb cannot rewrite yet** (`pcb:personal-part`, typically alarms stored by older Proton clients): edits are refused, edit it in the Proton web app; deleting it works.

`pcb serve` logs each refused write at warning level: `refused a CalDAV write`, with its code, calendar, href and reason, never the event's content. So a change Thunderbird keeps retrying silently shows up there. The same code and href is logged at most once per 10 minutes; the next line after that carries `repeated=N`, the refusals left out.

### Trusted members of shared calendars

A calendar shared with you with edit rights holds events written by its other members, and pcb refuses to edit those: it cannot verify who wrote them. You can change that, member by member: give pcb a member's address and public key, and pcb verifies the parts they authored with that key before re-signing them, so your calendar app can edit their events like your own. A meeting they organised with attendees stays an invitation, as before: only your reminders and your answer on it change ([Invitations](#invitations)).

- Add a member with `pcb trust add member@example.org --key-file public-key.asc`, or in the TRUSTED MEMBERS box of the account in `pcb-ui` (their email and the path of the key file). The key file holds the member's armored public key: ask them to send it to you (exported from Proton's web app, or with `gpg --export` on their machine). pcb refuses a file that holds no key, several keys, or a private key.
- Or let pcb fetch the key from Proton's key server instead, with no key file to handle: `pcb trust lookup member@example.org` fetches their public key (no sign-in needed) and shows its fingerprint, pinning nothing; then `pcb trust add member@example.org --confirm FINGERPRINT` fetches it again and pins it only when its fingerprint matches the one you pass (letter case and spaces ignored). A mismatch pins nothing and names both fingerprints, and a key rotated between the lookup and the add pins nothing too. In `pcb-ui`, the Fetch button of the TRUSTED MEMBERS box does the same: it shows the fingerprint in a confirmation dialog, and Add pins the key.
- **Check the fingerprint pcb shows against the member's own before relying on it** (the confirmation `pcb-ui` shows after an add repeats it): a key file could have been swapped on its way to you, and Proton's key server answers even for an address that does not exist, so a fetched key proves nothing on its own — checking the fingerprint with the member, through a channel you trust, is what makes the binding trustworthy. `pcb trust list` shows each member's fingerprint again, and `pcb-ui` shows it in full next to each member, with a Copy button.
- A part unsigned or not verifying is still refused, and so is any author neither yours nor trusted: trusting a member never makes pcb accept a forgery, and events by members you have not trusted stay read-only for edits, as before.
- The change takes effect at the next sign-in, as an address-key rotation does: sign out and in again, or restart the bridge. `pcb trust list` shows the list at once.
- `pcb trust remove member@example.org` makes pcb refuse that member's events' edits again, at the next sign-in. The list survives signing out; removing the account deletes it with the account.
- Deleting another member's event needs no trust: a delete re-signs nothing, so it works as before.

### Invitations

An invitation is an event someone else organises with attendees: its organizer is not one of your account's addresses (an alias of yours counts as yours) and it has at least one attendee, whether Proton added it to your calendar or you already answered it in the Proton web app. An event with someone else's organizer but no attendee, such as a ticket or booking `.ics` you imported (organizer `noreply@…`), is not an invitation: you edit and delete it as your own. On an invitation, as in Proton's apps, **only your reminders on it change**:

- Add, change or remove a reminder in Thunderbird: pcb writes it to Proton on its own (Proton's per-user reminder setting), never touching the organizer's event. This works whatever form the organizer's calendar app gave the event (a duration, a tentative status, a recurrence pcb could not write itself, such as "the second Monday of March every year").
- On a recurring invitation, a reminder goes on the whole series. A reminder set on one occurrence only is refused (403 `pcb:invitation`): Thunderbird sends it as a new exception, a change to the organizer's event. An occurrence the organizer already changed on its own keeps its own reminder, which you can change.
- Thunderbird's own lines (its stamps and `X-MOZ-*` properties) are ignored, and the save is answered as done (204). So is your participation status, unless the account's answers switch is on ([below](#answering-invitations-from-thunderbird)): with it off, answer in the Proton web app.
- Any other change (title, time, description, attendees, an occurrence moved or deleted) is refused (403 `pcb:invitation`).
- **Deleting the invitation** works. With the answers switch on, pcb first tells the organizer that you decline, if the event is still to come and you have not declined it ([below](#answering-invitations-from-thunderbird)). Otherwise the event is only deleted and the organizer is not told: cancelled, already declined or past, or with the switch off.
- Thunderbird's acknowledgement of a reminder (`X-MOZ-LASTACK`) is not kept on an invitation (storing it would mean writing the organizer's event), so a reminder you dismissed in Thunderbird may show again after the next sync.
- **When the organizer changes the meeting (moves it, edits it), Proton drops the reminders you set on it** (not on the events pcb adds for [an alias](#invitations-sent-to-a-simplelogin-alias)), and Thunderbird shows it without them after the next sync. Set them again after each change. pcb restoring them is tracked in https://github.com/Barben360/proton-calendar-bridge/issues/132.

### Answering invitations from Thunderbird

With the account's **answers** switch on (`pcb account answers on`, off by default, needs Proton to allow mail), pcb tells Thunderbird that the account takes part in scheduling, so Thunderbird lets you accept, decline or mark an invitation tentative:

- It works only on the account's own URL, `/dav/<local-id>/` (the one `pcb account` shows, and the one to give Thunderbird). pcb advertises scheduling (`calendar-auto-schedule` in the `DAV` header of `OPTIONS`) only there: on the older compatibility URLs the password chooses the account, which `OPTIONS` does not carry, so Thunderbird sees no scheduling and a participation status you change there is ignored as before.
- On the events you organise, every attendee is served with `SCHEDULE-AGENT=CLIENT` (added when the event is read, never stored). It tells Thunderbird that it sends the emails for those attendees itself: once scheduling is advertised, Thunderbird would otherwise expect pcb to send your invitations, updates and cancellations, which pcb does not do yet. So Thunderbird keeps emailing your meetings' attendees through its own mail identity, as with the switch off. Your events and invitations are otherwise served as before.
- When you answer, pcb sends the organizer one email from the address that was invited, then records your answer in Proton: your other devices and Proton's apps show it.
- Your reminders on the invitation are the ones Thunderbird saves with the answer, written as they are: a decline keeps them, and an answer saved without a reminder leaves the invitation without one.
- Answering a recurring invitation answers the whole series. Your answer on the occurrences the organizer had changed goes back to "not answered", as in Proton's apps. Answering a single occurrence is refused (403 `pcb:invitation-occurrence`).
- A calendar app that marks your attendee line `SCHEDULE-AGENT=CLIENT` says it tells the organizer itself: pcb then records the answer and sends no email. Thunderbird does not mark it: its "Do not send a response" only stops Thunderbird's own email, and pcb receives the same save as for an answer with a response. So **pcb emails the organizer even when you pick "Do not send a response"**.
- An invitation its organizer cancelled cannot be answered (403 `pcb:invitation`, "the organizer cancelled this event"), as in Proton's apps, and no email is sent. Its reminders still change.
- Changing your answer sends a new email. Saving the same answer again does not.
- **Deleting an invitation still to come declines it**: pcb emails the organizer as for an answer, then deletes the event, the whole series for a recurring one. Invited on several of your addresses, the one that accepted (or said maybe) declines; once one has declined, those that never answered do not count. If the email cannot be sent, the event stays and Thunderbird gets the error: try again, or turn the switch off to delete it without telling anyone. If pcb cannot answer as the invited address at all, it only deletes the event. A calendar app that sends `Schedule-Reply: F` with the delete asks that nobody be told, and pcb sends nothing. On the compatibility URLs pcb never tells the organizer.
- Turning the switch on or off changes every event's ETag and the calendars' sync tokens: Thunderbird downloads the calendars again, which is expected.
- Thunderbird reads what a server advertises when it starts and again every 30 minutes: after turning the switch on or off, restart Thunderbird to see it at once, or wait.

When an answer fails, pcb says which part did:

| Answer to the calendar app | What happened | What to do |
|---|---|---|
| 502 `pcb:reply-not-sent` | the email did not leave; nothing was recorded | answer again, unless the activity says `the reply would have shown one of your own addresses to the organizer` (only for an invitation sent to [an alias](#invitations-sent-to-a-simplelogin-alias)): answering again cannot work, so reply to the email in Proton Mail instead |
| 403 `pcb:aliases-off` | the invitation was sent to an alias and the aliases switch is off, so its time may be out of date; nothing was sent | turn the [aliases switch](#invitations-sent-to-a-simplelogin-alias) on again, then answer |
| 403 `pcb:alias-no-reply` | pcb has no address to answer through that would hide yours from the organizer; nothing was sent | answer from the email, in Proton Mail: with a link in it if there is one, since a reply could show the organizer your Proton address |
| 504 `pcb:reply-outcome-unknown` | Proton did not say whether the email left; nothing was recorded yet, and pcb never sends it again by itself | nothing: pcb keeps checking. If it finds the email sent, it records your answer; if Proton still has not sent it after 15 minutes, pcb deletes the draft and records nothing: answer again |
| 429 `pcb:too-many-answers` | the account sent 20 answers within the hour | wait for the time in `Retry-After` |
| 503 `pcb:answer-in-flight` | an earlier answer to this invitation is not finished, and pcb could not finish it now | wait for the time in `Retry-After` |

pcb also has answers for the saves that email a meeting's guests; they are in [a meeting with guests is not saved or deleted](troubleshooting.md#a-meeting-with-guests-is-not-saved-or-deleted). Nothing turns this on yet, so you will not see them.

When the email left but Proton did not record your answer, the save is answered as done (204), since the organizer has your answer: pcb keeps it as unfinished and logs `an answer could not be recorded yet`.

`pcb serve` finishes such answers by itself, also after a restart: it tries again after 30 seconds, 2 minutes, 10 minutes, then every hour. It gives up, without changing your answer in Proton, when:

- the event has ended, is gone, or no longer invites you;
- the organizer changed the event since: answer the new version (once the email left, a new time counts only if the organizer's app numbered the change, as most do);
- you answered differently elsewhere since: that answer stays;
- you turn the switch off.

If Proton records your answer but refuses the reminders saved with it, pcb does not try them again: its log says `Proton refused an answer's reminders`, and the event keeps the reminders it had.

Reminders you save while an answer is unfinished are the ones kept. Reminders you change in Proton's apps in that time are not seen: the ones saved with the answer replace them.

### Invitations sent to a SimpleLogin alias

When someone invites a SimpleLogin alias that forwards to your Proton mailbox, the email arrives but Proton does not add the event to your calendar: your Proton address is not among the guests. With the account's **aliases** switch on, pcb adds these events itself and keeps them up to date:

```sh
pcb account aliases on      # or "Add invitations sent to my SimpleLogin aliases" in pcb-ui
```

It is off by default and needs Proton to allow mail for the account. Which emails pcb reads, and what it trusts: [security](security.md#email-read-for-your-aliases).

- **New invitations.** While it serves the account, pcb looks for new ones after a sync, at most once a minute. It adds them to your default calendar (or the first one it can write to), with that calendar's default reminders. The first time, it looks 30 days back. An event that is already over is not added.
- **Changes.** When the organizer moves, edits or cancels the event, pcb applies it. Your reminders and the event's colour stay. Your answer stays too, unless the event's times or repetition changed or the organizer's email carries another one. A cancelled event stays in the calendar, marked cancelled.
- **Who can change it.** Only an email from the organizer's own address or, until the first one from there arrives, from the address that first sent the invitation to the alias. Any other is ignored. Another guest who writes to the alias before the organizer does can be that first sender, and then change the event and receive your answers until the organizer writes: [security](security.md#email-read-for-your-aliases).
- **Deleting.** A whole event you delete, in Proton's apps or through pcb, stays deleted, until a `pcb logout`: it forgets which events pcb added, so turning the switch on again adds those of the last 30 days' emails again. A single date you delete while its series stays is not remembered, as Proton deletes such dates by itself too: the organizer's next change to the series or to that date can bring it back, and pcb can put back at its next syncs a changed date you delete within 10 minutes of the organizer's email about the series.
- **Moving.** An event you move to another calendar is followed there. If you move a single date of a series alone, the organizer's later changes to that date are not applied.
- **The activity** (`pcb account answers`, or RECENT ACTIVITY in `pcb-ui`) lists the events added, updated and cancelled, and the emails ignored, with the reason.

**Answering** works as for any invitation, from your calendar app or [an agent](agents.md#answering-an-invitation), and needs the **answers** switch on as well. Proton's web app shows no answer buttons on these events.

- The organizer sees the alias, not your Proton address: the email goes through SimpleLogin, which passes it on as the alias. If the organizer invited your Proton address to the event too, you answer from that address, directly.
- pcb sends nothing if the reply would show one of the account's addresses, for example in the event's title or place, or in a comment an agent adds (`pcb:reply-not-sent`). Answering again does not help: take the address out of the comment, or reply to the email in Proton Mail. An address that merely contains yours there is refused too, such as `jean-marc@example.org` when yours is `marc@example.org`. The event's identifier (UID), the organizer's address and the alias do not count: every answer repeats them. pcb does not recognise other spellings of yours: `marc+work@example.org`, or the same name on another Proton domain.
- If Thunderbird does not offer to answer, restart it: it may not know yet that this alias is you.
- If the organizer does not see your answer though the activity says `sent`, ask them to look in their spam folder: an email passed on by SimpleLogin can land there, and pcb cannot know.
- An answer given with a link in the email goes to the organizer, not to pcb: your calendar shows it with the organizer's next update at best.

Limits:

- Only emails forwarded by SimpleLogin's own service, which Proton marks as such: no other forwarding service, and no SimpleLogin you host yourself.
- An email in Spam or Trash is not read, nor one that Proton flags as phishing or as failing the sender's DMARC check, nor one whose subject SimpleLogin starts with `[Possible phishing attempt]`. The activity does not list them. An invitation you move out of Spam is read only if you do so soon: once pcb has seen an email with an attachment that arrived more than 10 minutes after it, it no longer looks that far back. If SimpleLogin encrypts what it forwards with your PGP key, pcb does not see the invitation.
- At most 20 new events an hour for each account; the others are added later.
- An email pcb fails to read or apply is tried again after 30 seconds, 2 minutes, 10 minutes, then every hour, and given up after 7 days. A change Proton refuses for good is given up at once. The activity says so.
- An invitation is left out when your Proton address is invited too (Proton adds that one, or takes over the event pcb had added), or when Proton cannot store how it repeats.
- An invitation whose event is already in your calendar is left out too, except at the first reading, when pcb takes the event up if it names the same organizer and alias and the email comes from the organizer's own address.
- When two of your aliases are invited to one event, pcb adds it once, and only the emails to the alias it came through update it.
- An invitation to a single date of a series is shown but cannot be answered (`pcb:invitation-occurrence`).
- When the organizer changes a series, Proton may remove the dates changed on their own; pcb puts those that still hold back at its next syncs.

**Turning it off** (`pcb account aliases off`) stops the reading at once. The events stay but are no longer updated, so answering them is refused (`pcb:aliases-off`); an answer already begun finishes. Turned on again, pcb goes on from where it stopped.

**Signing out** turns the switch off and forgets these events. If you turn it on again after a new login, pcb looks 30 days back, as the first time: it takes up an event again only if the organizer's own address sent its invitation in that time. The others stay in your calendar, without updates and without a way to answer them, and an event you had deleted can come back.

### When Thunderbird disables a calendar

For a calendar without offline support, Thunderbird shows a generic error after a refused write and then **disables the calendar** until you enable it again. With offline support it keeps the change locally and retries it silently.

Subscribe to pcb calendars with "Offline support" checked: the default in the New Calendar dialog, otherwise in the calendar's properties. To recover a disabled calendar, enable it again in its properties, and look for the `refused a CalDAV write` line to see why.

### When a calendar stays read-only in Thunderbird

Thunderbird remembers a calendar it once saw as read-only and never clears that by itself. If pcb now lets you write it (you were given edit rights, or an upgrade fixed it: before 0.7.1, calendars shared with you with edit rights were read-only), open the calendar's properties in Thunderbird, untick **Read Only**, and tick **Switch this calendar on** if it was disabled. `pcb calendar list` shows whether pcb lets you write it (`read_only` false).

### 503 and 412 answers

- **503, Thunderbird tries again later:** Proton is unavailable, rate limiting, or asking for a human verification (`pcb serve` logs it: open the Proton web app from the same network and complete it), or a change cannot be confirmed by reading it back. pcb's cache then holds whatever Proton holds, which Thunderbird sees at its next sync.
- **412, Thunderbird offers its conflict dialog:** someone changed the same event elsewhere in the meantime. For an answer to an invitation, it means no email left: the organizer may have moved the event, so look at its time again before you answer.

## Other CalDAV clients

Thunderbird downloads whole calendars. Other clients, such as Noctalia's calendar, search instead: "the events between these two dates", with repeating events expanded into their occurrences by pcb. pcb answers these searches (`calendar-query`) as the CalDAV standard defines them: date ranges, text in a property, a property or parameter that is present or absent.

- All-day events and times without a time zone are read in the time zone the client sends with its search; a client that sends none gets them read in UTC, so an all-day event can show up in a search that ends shortly after midnight in your own zone.
- An event pcb cannot fully read (a repeat rule Proton does not offer, an unknown time zone) is always returned, so a search never hides it.
- A search that matches more than 1 000 events with their content, or expands one event into more than 1 000 occurrences, is refused (507): narrow its dates.

Clients can also ask for a calendar's busy time (`free-busy-query`): pcb answers with the busy periods between two dates, without titles or other details.

- An event marked "free" (transparent) or cancelled is not busy; a tentative one is busy, marked tentative. An event you declined but still keep in the calendar counts as busy here (the CalDAV standard has no notion of who declined), unlike in pcb's agent tools.
- All-day events and times without a time zone are read in UTC: the request carries no time zone.
- An event pcb cannot fully read adds no busy time.
- More than 1 000 occurrences of one event between the two dates, or more than 100 000 busy periods in all, is refused (507). A request without an end date over a repeating event with no end is refused this way: send both dates.

## The CalDAV listener

The listener comes from `[caldav]` in `config.toml`, or from `pcb serve --listen`:

```toml
[caldav]
listen = "0.0.0.0:8443"        # default 127.0.0.1:1080
hostnames = ["pcb.lan"]        # names clients use; the first one is in the printed URL
# tls_cert = "/etc/pcb/cert.pem" # your own certificate: both keys or neither
# tls_key = "/etc/pcb/key.pem"
```

- A loopback address serves plain HTTP; any other one serves TLS 1.2+ only. With `tls_cert` and `tls_key`, every address serves TLS.
- `0.0.0.0` listens on IPv4 only; `[::]` is dual stack.
- `config.toml` refuses port `0`: the port would change at every start and break the URL saved in your client. `pcb serve --listen` still accepts it for a one-off run.
- `pcb doctor` tries to bind the port while no daemon answers, and fails when another program holds it.

After editing, restart pcb (`pcb service restart` for the service, "Restart bridge" in `pcb-ui`).

### TLS and the certificate

Without `tls_cert`/`tls_key`, pcb generates a self-signed certificate and reuses it:

- ECDSA P-256, valid 825 days;
- for the hostnames, `localhost` and the bind address or, on `0.0.0.0`/`[::]`, every interface address;
- in `tls/` of the state directory (directory 0700, key 0600, narrowed again at each start; files of another user are refused).

It is replaced, with a warning, when a hostname or a specific bind address is no longer covered, under 30 days remain, or the stored pair is unreadable or mismatched. A certificate of your own that has expired or is within 30 days of expiry gets a warning at start.

`pcb serve` and `pcb doctor` print its SHA-256 fingerprint. Thunderbird shows a certificate exception dialog on first use: confirm the exception only when its SHA-256 fingerprint is the printed one. Do so again after a replacement: `pcb serve` logs a warning naming the old and the new fingerprint when it replaces one.

A failed TLS handshake (a port scan) is logged at debug level only.

### Request limits

| Limit | Answer above it |
|---|---|
| a PUT body of at most 8 MiB | 413 |
| a PROPFIND or REPORT body of at most 1 MiB | 413 |
| a requested property name or namespace of at most 256 bytes | 400 |
| a search (`calendar-query`) returning at most 1 000 events with their data, and at most 1 000 occurrences of one event when the client asks pcb to expand repeating events | 507 |
| a busy-time request (`free-busy-query`): at most 1 000 occurrences of one event and 100 000 busy periods | 507 |

If `clients.json` cannot be read, CalDAV answers 503 with `Retry-After: 30` (logged once) instead of refusing every password: repair or restore it.
