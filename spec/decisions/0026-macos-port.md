# 0026 — macOS port: pcb-ui as an app, started by launchd, the key in the login keychain

- **Date**: 2026-12-15
- **Decided by**: author (a full port although nobody on the project has a Mac; tested in CI as far as it goes, then handed to a real user; Thunderbird only for now, Apple Calendar later, https://github.com/Barben360/proton-calendar-bridge/issues/127), the rest the agent's calls
- **Status**: accepted, built, tested in CI only; the live check (`spec/HUMAN-CHECKS.md` step 17) is to come. Amends SPEC §3 (a GUI on macOS leaves "not planned"), §7.3, §13 and decision 0015

Both binaries run on macOS 13 or later (the floor of the Go toolchain), arm64 and amd64. `pcb doctor`'s `platform` line warns `runs, tested in CI only` until step 17 passes.

- **Run model.** `pcb-ui` is the bridge, as on Windows; no launchd service of `pcb serve`. "Start at login" writes the LaunchAgent `~/Library/LaunchAgents/io.github.barben360.pcb-ui.plist` (`RunAtLoad`, `LimitLoadToSessionType` Aqua, no `KeepAlive`: Quit means quit) that runs the bundle's executable with `--background`. `pcb install` and `pcb service …` exit 20, `no service on macOS`.
- **The app.** `pcb-ui.app`, a menu bar app, bundle identifier `io.github.barben360.pcb-ui`, built by `make macapp` on a Mac (cgo), ad-hoc signed. `install.sh` puts it in `~/Applications` and `pcb` in the prefix; a release's darwin archive holds both. pcb-ui answers two Apple events GLFW does not serve for an app that hides its window: *reopen* shows the window, *quit* drains the bridge and ends the app (GLFW answers "cancelled", which would stop a logout). It opts out of macOS's relaunch at login (a second copy beside the LaunchAgent's) and, while it runs, of App Nap.
- **Secrets.** The sealer keeps its name, `secret-service`, and its one-item-per-state-directory contract; on macOS its keyring is the login keychain, reached by running `/usr/bin/security`. The key goes over its standard input, never in an argument. Its exit code after `-i` is always 0, so its stderr decides, and the item is read back. `security` opens a dialog on a locked keychain and waits, so the state is asked first (`SecKeychainGetStatus`, through `osascript`), and a locked keychain waits like a locked Linux keyring; so does one whose tool did not answer in time (a Mac busy at login). Every command names the default keychain: without a name `security` searches them all. `PCB_KEYCHAIN` names another keychain file (the tests).
- **Control socket.** The Unix socket, with the peer's user checked through `LOCAL_PEERCRED`; a peer that cannot be read is refused.
- **Directories** stay `~/.config/pcb` and `~/.local/state/pcb`: `pcb` on macOS already used them.

Why:
- The Security framework ties an item to the program that made it, by its code signature. Without a Developer ID, `pcb`, `pcb-ui` and each new version are strangers to each other, and macOS would ask for the keychain password at each; `pcb` would also need cgo. Through `security` there is one program, always the same. The price: the user's other programs can read the item without a question, as with the Secret Service and the key file (SPEC §7.3).
- Not signing costs a command after a browser download (quarantine); the `curl` install line is not quarantined. A Developer ID costs a yearly fee and an identity of the author's: later, if testers come.

Consequences and limits:
- Not seen by anyone yet: a real login and logout, notifications, the menu bar icon by eye, Thunderbird on a Mac, sleep and wake. CI cannot show them.
- A state created before this port on a Mac keeps its key file.
- Cost if wrong: the keychain sits behind `seal.Keyring`, the LaunchAgent behind `internal/launchagent`; either can change without touching a state sealed with a key file.

Next (separate projects): the live check with a tester; Apple Calendar; a Developer ID signature and notarization.
