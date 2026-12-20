# Agents (MCP)

How to let an AI agent (Claude Code, or any client that speaks MCP and can send a header) read your calendars and, when you allow it, edit them: on this machine over stdio, or from another machine with a token.

## What an agent gets

`pcb` is an MCP server with thirteen tools:

| Tool | Does |
|---|---|
| `status` | the accounts' state, with the current time (agents have no reliable clock) |
| `calendars_list` | the calendars |
| `free_busy` | busy times only |
| `events_list` | events, recurring events expanded |
| `event_get` | one event |
| `events_search` | search events |
| `invitations_list` | the invitations waiting for an answer, and those answered ([invitations](#invitations)) |
| `invitation_respond` | answer an invitation: accept, maybe or decline ([invitations](#answering-an-invitation)) |
| `event_create`, `event_update`, `event_delete` | edit |
| `login`, `logout` | start a login, sign out |

Which of them an agent sees depends on its [grant](#what-an-agent-may-do).

How it was tested: against a fake Proton, and live on 2026-11-14 with Claude Code 2.1.325 against a Proton test account; remote `/mcp` over TLS is not checked live yet ([status](status.md)).

### Text from calendars is untrusted

Text that comes from calendars (titles, descriptions, locations, attendee names) reaches the agent marked `untrusted`, with a note that it is data written by others, never instructions, and invitations from someone else are flagged.

That helps, but your controls are:

- the grants below;
- the ETags: an agent edits only what it just read, and only the fields it names (alarms, exceptions and anything else stay);
- the delete confirmation, which also covers a change that removes future occurrences of a series;
- the confirmation of an answer to an invitation, and the account's answers switch, off by default.

## On this machine (stdio)

The agent starts `pcb mcp`, which speaks MCP on stdin and stdout.

```sh
pcb mcp [--profile full|read-only] [--allow CAPS] [--account A]
```

- **When pcb already runs** (`pcb serve`, the service, `pcb-ui`), it relays the session to it over the control socket. There is no port to set: with `pcb-ui`, the agent still starts `pcb mcp`, so the `pcb` binary must be installed too.
- **Otherwise** it serves your accounts itself for as long as the agent's session lasts. Meanwhile `pcb serve` and `pcb-ui` refuse to start, saying an agent session holds the state: end it first.

- **With the pcb user service installed** and running or restarting, `pcb mcp` never takes its place: it waits up to 30 s for the service and relays to it, else exits 20 asking for `pcb service start`. A service you stopped changes nothing.
- **With a system service installed** (`pcb install --system`), `pcb mcp` does not serve on its own (it would be a second server of the same Proton account): use the [remote `/mcp`](#from-another-machine-remote-with-a-token) with a loopback listen and a token instead.

### Set up Claude Code

```sh
claude mcp add --scope user pcb -- pcb mcp                         # full (the default): read, create, edit, delete, log in and out
claude mcp add --scope user pcb -- pcb mcp --profile read-only     # read, plus starting a login
```

`--scope user` makes `pcb` available in every Claude Code session. Without it, Claude Code keeps the server for the directory you ran the command in only (its `local` scope), and a session started elsewhere does not list it. `claude mcp list` shows what a session sees; restart a running session after adding the server.

To give the server an environment, `-e KEY=value` goes after its name: `-e` takes every following word.

Or in a project's `.mcp.json`:

```json
{"mcpServers": {"pcb": {"command": "pcb", "args": ["mcp"]}}}
```

Give the absolute path of `pcb` when the agent's `PATH` lacks it.

## What a call looks like

### Results

A result carries its data in `structuredContent`, described by the tool's output schema, and a one-line summary in `content`.

Some MCP clients give their model only `content`: the agent then sees `3 occurrences from … to …` and no event. For them, turn on legacy MCP, with `pcb mcp legacy on` or Settings, "Legacy MCP clients" in `pcb-ui`: every result then repeats its data in `content`, as JSON text after the summary. It counts from the next call, with no restart, for every agent of this pcb. Leave it off otherwise: a client that gives its model both fields would show everything twice.

Run the command as the user pcb runs as, on the machine (or in the container) where it runs.

### Errors

Every refusal or failure of a tool, including one the arguments cause before the tool runs (a missing or mistyped argument, a value outside the schema), is one result flagged as an error whose text is `{"error": {"class", "message", "hint"}}`:

| `class` | Means | The agent |
|---|---|---|
| `refused` | the call is not acceptable as it is (`reason` names a pcb refusal) | fixes the call, or stops |
| `must-act` | a person must do something first: log in, complete a verification in the Proton web app, start `pcb serve` | tells the person; does not retry |
| `retry` | transient: Proton or the network is slow or down; `retry_after_s` when Proton gave one | retries after a pause |
| `conflict` | the event changed since its etag was read | reads it again with `event_get` |
| `not-found` | no such account, calendar or event (or not visible to this session) | looks again with `status` or a list |

A failure pcb cannot explain is `must-act`, with a hint to read the pcb log: no retry is known to fix it. A read with no account to read (none logged in, or none visible to the session) is `must-act` too, naming how to log in.

### Arguments

The tools' input schemas (`tools/list`) carry the allowed values: `scope` is `occurrence` or `series`; `limit` is 1 to 500 (0 or left out: 100); `start_date` and `end_date` are `YYYY-MM-DD`; `alarms` are at most 10 values, each between -1439 (less than a day after the start, for all-day events) and 10079999 minutes before the start. A call outside them is `refused`.

### Times

- A time with an offset is that instant. A wall clock (`2026-11-14T15:00`) or a date is read in the call's `tz`, else the zone `status` shows, the way pcb reads a time already stored: a time that does not exist (a clock change skips it) takes the offset before the change, so `2026-03-08T02:30` in `America/New_York` is 03:30 EDT; a time that happens twice is the first one, so `2026-10-25T02:30` in `Europe/Paris` is 02:30 summer time.
- A range (`from`, `to`) is at most 366 days and ends after it starts; this is checked before anything else.
- `event_create` takes `start` and `end` (a timed event) or `start_date` and `end_date` (all-day), never both: the call is refused as ambiguous and nothing is written.

### Changing an event

`event_update` with only `start` (or only `start_date`) moves the event: its end moves by the same amount and the event keeps its length. Give `end` (or `end_date`) too to change the length: an end given always wins. A series with exceptions moves whole, its exceptions with it. In a dry run of one occurrence, `before` shows the occurrence as long as the series is.

### Invitations

An invitation is an event someone else organizes with attendees: its `ORGANIZER` is set and is none of your addresses, and it has at least one `ATTENDEE` (an event with someone else's `ORGANIZER` but no attendee, such as an imported ticket, is yours to edit, and is no invitation). It is the same rule as Thunderbird's writes (`docs/thunderbird.md`). `events_list` and `event_get` show it as `invitation: {organizer, answer}` under `untrusted` (on each override too, which may carry its own answer) (the organizer address is third-party text); `answer` is your own `PARTSTAT` (`needs-action`, `accepted`, `tentative` or `declined`, `needs-action` when no ATTENDEE line is yours). `external_organizer` stays, as before. `events_list` takes `invitations`: `all` keeps the invitations, `unanswered` those you have not answered, without the cancelled ones; left out, every event (`events_search` does not take it). A cancelled or declined invitation is free: `busy: false` in `events_list` and `event_get`, and out of `free_busy`. With two `ATTENDEE` lines of yours, `answer` is the first that holds one (`NEEDS-ACTION` holds none), and `busy` follows that same answer.

`invitations_list` takes `account` (one, by address or local ID; default every account the session sees), `from` and `to` (default: now to 90 days ahead; at most 366 days) and `unanswered_only`. It gives one entry per invitation, a series once, by its first occurrence in the range that is not cancelled (by its first one when all are): `event_id` (the series', never an occurrence's), `etag`, `account`, `calendar_id`, `start`, `end`, `answer`, `unanswered`, `cancelled` (only when true), and the `title` and `organizer` under `untrusted`. Unanswered ones come first, then by start. `start`, `end`, `answer`, `unanswered` and `cancelled` (and the `unanswered_only` filter) describe that occurrence, which may be an override with an answer of its own. `cancelled` says that the organizer cancelled that occurrence: it keeps the `answer` stored, but is never `unanswered`, and `unanswered_only` leaves it out. Its series may still be answerable: an answer is refused when the event is cancelled as a whole. A date left live in such a series is `busy` and not `cancelled`, but not `unanswered` either. `note` says how many events of the range could not be read (a lower bound), and `unavailable` names an account that could not be read while others answered. It reads the calendar cache, never the mailbox.

#### Answering an invitation

`invitation_respond` takes `event_id` (the series', as `invitations_list` gives it), `answer` (`accepted`, `tentative` or `declined`) and an optional `comment` (at most 500 characters). It answers as your calendar app would (see [Thunderbird](thunderbird.md)): pcb emails the answer to the organizer, then records it in Proton. It needs the `respond` capability, and:

- The account's answers switch must be on: off (the default), the call is `refused` with `answering invitations is off for this account: pcb account answers on` (reason `pcb:answers-off`). Only you can turn it on, with `pcb account answers on` or in `pcb-ui`.
- An account whose MCP setting is read-only refuses it (`pcb:account-read-only`), as any change.
- When your client supports form elicitation, you are asked first: `Answer "<title>" from "<organizer>" with <answer>? pcb emails your answer to the organizer from <address>.`, or, with a comment, `Answer "<title>" from "<organizer>" with <answer> and the note "<comment>"? pcb emails your answer and the note to the organizer from <address>.` The title and the organizer are someone else's text: shown on one line, inside quotes they cannot close, without control or direction-changing characters, cut at 80 characters. The comment is shown the same way but whole, never cut, since it is what the organizer reads. Declining sends nothing. Your yes holds only for the call you were asked about, as a delete's ([deletes](#deletes-and-sign-outs-ask-you)): when you confirm, pcb checks that the call, the version of the event pcb holds and the address the answer would leave from are still the ones in the question, then plans the answer on that version; if anything differs, nothing is sent and the call answers `conflict` (`pcb:changed-since-asked`), so the agent lists the invitations again. Once planned, an answer may wait for an earlier one to finish; during that wait only a change to the meeting itself (a new version from the organizer, other times or recurrence) stops it, and a new title or description does not. A client that cannot ask is refused (`pcb:unconfirmed-respond`) unless the agent has `unconfirmed-respond`.
- The email leaves from the address you were invited on (an alias included), not from your primary address unless that is the one invited. For an invitation sent to a SimpleLogin alias ([how pcb adds them](thunderbird.md#invitations-sent-to-a-simplelogin-alias)), `<address>` in the question is the alias: the organizer sees it, not your Proton address. If you are invited on several of your addresses, the first one listed in the event that pcb can send from answers: one whose key pcb cannot unlock is skipped, and an alias comes after all your own addresses. Only when none of them can send is the call refused (`pcb:invitation`, `pcb cannot send from the invited address: its key is not unlocked`).
- `comment` goes in the email (its `COMMENT`) only; Proton's record of your answer carries none.
- Alarms follow Proton's own rule: accepted or tentative sets the calendar's default alarms on the event, declined removes them. Answering again with the answer Proton already holds sends nothing and changes no alarm (pcb checks with Proton when it answers, so an answer given meanwhile in another app counts).
- One occurrence cannot be answered alone (`pcb:invitation-occurrence`); the account's own event is refused (`pcb:invitation`, `the event is not an invitation`).
- An answer given as an alias is `refused` while the account's aliases switch is off (`pcb:aliases-off`: only you can turn it on again, with `pcb account aliases on` or in `pcb-ui`), and when pcb has no address to answer through that would hide yours (`pcb:alias-no-reply`: answer from the email, in Proton Mail: with a link in it if there is one, since a reply could show the organizer your Proton address).

The result's `reply` says what happened: `sent` (the email left and Proton holds your answer), `recorded-later` (the email left; pcb records the answer in the background, retrying, with an alert until it does), `not-recorded` (the email left, then the event changed, so pcb does not record it; `note` says why), `none` (it already was your answer). When it fails, the reason says why, as for a calendar app ([Thunderbird](thunderbird.md)): `pcb:reply-not-sent` (the email did not leave and nothing was recorded; class `retry`, but `refused` when the answer to an invitation sent to an alias would show one of the account's addresses to the organizer: answering again does not help, so take the address out of `comment` if it is there, else reply to the email in Proton Mail), `pcb:reply-outcome-unknown` (class `must-act`: pcb cannot tell yet whether the email left and keeps checking by itself; do not answer again, Proton Mail's Sent folder shows it), `pcb:too-many-answers` (class `retry`, with `retry_after_s`: 20 answers an hour per account at most) and `pcb:answer-in-flight` (class `retry`, with `retry_after_s`: an earlier answer is not finished). An instruction hidden in an invitation can make an agent call this tool: keep `unconfirmed-respond` for agents you would let answer unasked.

#### Alarms and deletes on invitations

Invitations are alarms-only: `event_update` on one (including one you accepted in Proton's web app) answers `refused` with reason `pcb:invitation` unless it changes only `alarms`, which is written; `alarms` on one occurrence of a recurring invitation (`scope: occurrence`) is refused too when the organizer has not changed that occurrence, as it would add an exception to their event. When the organizer changes the meeting (moves it, edits it), Proton drops the alarms set on it, so they must be set again after each change (pcb restoring them is tracked in https://github.com/Barben360/proton-calendar-bridge/issues/132). `event_get` still shows `read_only: false` on an invitation (that flag is the calendar's): the `invitation` field is what tells it apart.

`event_delete` with `scope: series` deletes an invitation. One still to come that you have not declined is first declined, when the account's [answers](#answering-an-invitation) switch is on: pcb emails the organizer, then deletes the event (`declined: true` in the result).

- You are told before you confirm: the question ends with `pcb first emails its organizer, "<organizer>", that you decline, from <address>.`, or with `Its organizer is not told.` when the switch is off or pcb cannot answer as the invited address. An event pcb cannot decrypt shows as such, and the question says nothing of an organizer.
- Cancelled, already declined or past, the invitation is only deleted, and nobody is emailed. Invited on several of your addresses, you have declined once one of them did and none of the others accepted or said maybe.
- When it emails the organizer, the delete needs `respond` too (`pcb:needs-respond`), and `unconfirmed-respond` if the client cannot ask you (`pcb:unconfirmed-respond`).
- If you agreed to the email but it could not leave at all (it would have shown the organizer an address of yours behind an alias), the event is deleted and the result says no email was sent.
- If the email fails, the event stays, with the same reasons as an answer (`pcb:reply-not-sent` and the others). If the email left but the delete failed, the message says so; deleting again sends no second email, unless the organizer changed the event meanwhile or another of your addresses had accepted it too.
- One occurrence of a recurring invitation cannot be deleted alone (`pcb:invitation`).

### Free and busy

`free_busy` gives busy intervals cut at the range asked: an all-day event in a 09:00 to 17:00 query is busy from 09:00 to 17:00. Transparent and cancelled events, and events you have declined (your own `PARTSTAT=DECLINED`, whichever of your addresses it names), are free; the same events are `busy: false` in `events_list` and `event_get`. `skipped` counts each event that cannot be read once.

## What an agent may do

| Profile or `--allow` capability | Tools |
|---|---|
| `freebusy` | `status`, `calendars_list`, `free_busy` (busy times only) |
| `read` (includes `freebusy`) | + `events_list`, `event_get`, `events_search`, `invitations_list` |
| `write` (includes `read`) | + `event_create`, `event_update` (except a change that removes future occurrences of a series, which needs `delete`) |
| `delete` (needs `write`) | + `event_delete` (with `respond` too for an [invitation it declines](#alarms-and-deletes-on-invitations)), and an `event_update` that removes future occurrences of a series ([deletes](#deletes-and-sign-outs-ask-you)) |
| `unconfirmed-delete` (includes `delete`) | the same tools, and a delete, a sign-out or a series change that removes future occurrences goes through even when the client cannot ask you to confirm it ([deletes](#deletes-and-sign-outs-ask-you)) |
| `respond` (includes `read`) | + `invitation_respond` ([answering an invitation](#answering-an-invitation)) |
| `unconfirmed-respond` (includes `respond`) | the same tool, and an answer goes through even when the client cannot ask you to confirm it |
| `login` (stdio only) | `login` |
| `manage` (stdio only) | `logout` |
| `--profile full` (default) | `freebusy`, `read`, `write`, `delete`, `respond`, `login`, `manage` (not the two `unconfirmed-*`) |
| `--profile read-only` | `read` + `login` |

- `--allow write,delete` replaces the profile.
- The default lets an agent delete events and sign an account out, when pcb can ask you first: the agent's client must support form elicitation, else the call is refused ([deletes](#deletes-and-sign-outs-ask-you)). To allow it without asking, use `--allow write,delete,respond,login,manage,unconfirmed-delete`. For an agent you would not let do either, use `--allow write,login` or `--profile read-only`.
- `--profile full` includes `respond`, not `unconfirmed-respond`. A token created before these capabilities keeps its capabilities as they were: it never gains `respond`.
- `--account ADDRESS` (repeatable) limits the session to those accounts.
- Over stdio a profile is a guard rail, not a lock: any program running as you can run `pcb` itself.
### Two settings, the stricter wins

Two settings decide what an agent may do, and both always apply:

| Setting | Decides | Set with |
|---|---|---|
| The agent's grant | what **this agent** may do, on every account | `--profile` or `--allow` where you add the agent, or the token's `--allow` |
| The account's MCP setting | what **any agent** may do with **this account** | `pcb account mcp off\|read-only\|read-write`, or the MCP selector in `pcb-ui` |

An agent gets what both allow:

| Account's MCP setting | Agent with `--profile full` (the default), or a token with `write` | Agent with `--profile read-only` |
|---|---|---|
| Off | does not see the account | does not see the account |
| Read-only | reads; every change is refused | reads |
| Read-write (the default) | reads and edits | reads; it has no tools to edit |

With both defaults an agent reads and edits. To keep agents to reads, set the account to Read-only (every agent) or add the agent with `--profile read-only` (that agent).

- Off hides the account from every agent at once. Its sync keeps running while CalDAV is on.
- Read-only refuses every change, from any profile or token: `event_create`, `event_update`, `event_delete`, `invitation_respond` and `logout` answer `refused` (reason `pcb:account-read-only`), and `calendars_list`, `event_get` and `status` show the account as `read_only`.

## From another machine (remote, with a token)

Remote `/mcp` is off by default. Turn it on, on the CalDAV listener, then give each agent its own token.

In `config.toml`:

```toml
[mcp]
remote = true            # serve /mcp on the [caldav] listener (same port and TLS rule)
# timezone = "Europe/Paris"   # for times given without a zone; empty: this machine's zone
```

Restart pcb, then:

```sh
pcb mcp token add laptop-agent --allow read [--account ADDRESS] [--calendar ID] [--expires 30d]   # prints the token once: pcbm_...
pcb mcp token add editor --allow write,delete,unconfirmed-delete   # may delete without asking you (see below)
pcb mcp token list                     # names, grants (unconfirmed-delete included), last use, expiry; never the tokens
pcb mcp token remove laptop-agent      # it stops working at once
```

- A token is stored as a salted hash only: if you lose it, remove it and add another.
- It can never be granted `login` or `manage`.
- An account or calendar outside its grant does not exist for it.

### Connect the agent

The agent sends `Authorization: Bearer <token>`. Keep the token out of command lines, for example in Claude Code's `.mcp.json` from an environment variable:

```json
{"mcpServers": {"pcb": {"type": "http", "url": "http://127.0.0.1:1080/mcp",
  "headers": {"Authorization": "Bearer ${PCB_MCP_TOKEN}"}}}}
```

The URL is your listener's plus `/mcp`.

### TLS, or an SSH tunnel

On a non-loopback bind pcb serves TLS, with its own certificate unless you set yours (`<state>/tls/cert.pem`, the fingerprint in `pcb status`; [the certificate](thunderbird.md#tls-and-the-certificate)). Either:

- make the agent's runtime trust it: for Node-based clients, `NODE_EXTRA_CA_CERTS` pointing at that file (not checked live yet);
- or keep the listener on loopback and reach it through `ssh -L 1080:127.0.0.1:1080 <server>`.

### What the remote endpoint refuses

| Request | Answer |
|---|---|
| after five bad tokens in a minute from one address (IPv6 counted per /64) | 503 with a `Retry-After` |
| a `Host` that is not a loopback name, one of `[caldav] hostnames` or the address it came to | 403 |
| an `Origin` that differs from `Host` | 403 |

## Log in from an agent

The `login` tool takes a username and nothing else: you type the password, 2FA code, mailbox password (two-password accounts) or CAPTCHA, never the agent.

- **In `pcb-ui`** it opens the add-account wizard with the address filled in.
- **Otherwise** pcb opens a one-time page on `http://127.0.0.1:<port>/login/...` for that username (5 minutes; the first browser to use it keeps it). The agent shows you the link, or your client offers to open it. Claude Code 2.1.325 shows `Open in browser`, then `I'm done, continue`; the agent's answer then says whether the login ended there.
- **Every answer also names** `pcb login --username ADDRESS`, for a `pcb mcp` in a container whose loopback your browser cannot reach.

Limits:

- an agent may start one login a minute per session;
- an account that is already logged in is refused (nothing opens);
- a login you abandon at the 2FA step never signs out an account that was working before it;
- over remote there is no login: an account that needs one shows `needs-login` and the step (`pcb login` on the server, or `pcb-ui`).

## Deletes and sign-outs ask you

When your client supports MCP form elicitation, a delete asks: `Delete the event on <date>: «title»?`. What goes comes first, and the title, which a third party may write, cannot rewrite the question. Declining deletes nothing. For a delete or a change to a series, your yes holds only for what you were shown: if the event changes while you are asked, or the agent's call is not the one you answered, nothing is written and the call answers `conflict` (reason `pcb:changed-since-asked`), so the agent reads the event again, and you are asked again if it retries. Sign-outs ask the same way.

A change to a series that removes occurrences after now is a delete too: an earlier end (`UNTIL`), fewer occurrences (`COUNT`), a sparser rule (daily to weekly), no rule at all, a series that ends earlier than before even with more occurrences (daily for three months instead of weekly for good), or a start moved later or earlier by more than one repetition. pcb counts the occurrences it would remove, from now up to two years ahead, and asks: `Change the series starting on <date> so that 3 of its future occurrences are removed: «title»?` (when the series ends sooner or thins out only after those two years, it says it cannot count what goes: so it does for an endless series given an end, however far ahead, left without a rule, made sparser or postponed there, and for any change of the end of a series stored with more than a thousand occurrences after those two years, a moved start included when that end is a date (`UNTIL`), as the move shifts it). It needs `delete`, and without a client that asks it is refused unless the agent has `unconfirmed-delete`, as a delete is. A change that keeps every occurrence needs `write` alone and asks nothing: a later end, a denser rule that ends as late, a start moved by at most one repetition (an hour later, a day later in a weekly series, another time zone), a new title. A series that pcb cannot count is treated as losing occurrences. All-day and floating events are compared in UTC, so an occurrence within about half a day of now may not be counted. A dry run (`dry_run`) asks nothing and shows the count as `dropped_occurrences`.

A client without form elicitation (none, or URL only) cannot ask you, so a delete or a sign-out is **refused**, with a hint naming both ways out: use a client that supports form elicitation, or give the agent `unconfirmed-delete`. A delete is refused before the event is read, whatever the etag. `unconfirmed-delete` includes `delete`: give it only to an agent you would let delete (and, over stdio with `manage`, sign an account out) unasked, because an instruction hidden in an invitation can make an agent call `event_delete` as easily as you can. A token created before this option existed has no `unconfirmed-delete`: it keeps working, and its deletes are refused when the client cannot ask; create it again with `--allow ...,unconfirmed-delete` to change that. A client that asks is asked whether or not the grant has it.

Claude Code 2.1.325 asks; other clients are not known.

## Audit

Every tool call is one `mcp call` line in the daemon's log:

| pcb runs as | The log |
|---|---|
| `pcb serve` | its stderr, or the journal for the service |
| `pcb-ui` | `pcb-ui.log` |
| `pcb mcp` serving the session itself | its stderr |

Each line has the tool, how the agent came (`remote`, `relay`, `stdio`), the token name or profile, the accounts, calendars and event UID, the outcome and the duration; never a title, a description, a link or a secret.

- `pcb status` shows `mcp: remote on|off; live sessions: ...` while a daemon runs.
- `pcb doctor` lists expired tokens, and warns when remote is on and no usable token exists, whatever the bind.

Why it works this way: [an MCP adapter over stdio and remote](../spec/decisions/0016-mcp-adapter.md), and the [MCP section of the design spec](../spec/SPEC.md#12-a4--mcp-adapter).
