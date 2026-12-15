#!/usr/bin/env bash
# Runs pcb-ui.app on a Mac as a person would: its bundle and signature, then
# in the logged-in session a start, the window, a close to the menu bar, a
# reopen, a quit, and a start by launchd from the LaunchAgent. The pcb beside
# it asks the running app for its status. Bash 3.2, no GNU-only tool. Its own
# directories, under a temp directory; no account, no login. SHOTS, when set,
# gets screenshots. Prints PASS last.
# Usage: [SHOTS=DIR] [SOFTGL=1] scripts/release/macapp-smoke.sh APP PCB VERSION
#   Needs a graphical session with OpenGL; SOFTGL=1 draws with macOS's software
#   renderer, on a Mac without 3D acceleration (softgl.m). It loads and unloads the agent
#   io.github.barben360.pcb-ui: not on a Mac where pcb-ui is in use.
set -euo pipefail

die() { echo "macapp-smoke.sh: $*" >&2; exit 1; }
ok() { echo "ok   $*"; }

(($# == 3)) || die "usage: macapp-smoke.sh APP PCB VERSION"
here=$(cd "$(dirname "$0")" && pwd)
app=$(cd "$1" && pwd) pcb=$(cd "$(dirname "$2")" && pwd)/$(basename "$2") version=$3
id=io.github.barben360.pcb-ui
exe=$app/Contents/MacOS/pcb-ui
domain=gui/$(id -u)
[[ -x $exe && -x $pcb ]] || die "missing $exe or $pcb"
[[ -z $(pgrep -x pcb-ui || true) ]] || die "a pcb-ui is running: quit it first"

# Short: a Unix socket's path has 103 bytes at most.
work=$(mktemp -d /tmp/pcbapp.XXXXXX)
work=$(cd "$work" && pwd -P)
export PCB_CONFIG_DIR=$work/config/pcb PCB_STATE_DIR=$work/state/pcb PCB_UPDATE_CHECK=off PCB_CRASH_REPORTS=never
envs=(--env "PCB_CONFIG_DIR=$PCB_CONFIG_DIR" --env "PCB_STATE_DIR=$PCB_STATE_DIR" --env PCB_UPDATE_CHECK=off --env PCB_CRASH_REPORTS=never)
preload=

cleanup() {
  rc=$?
  launchctl bootout "$domain/$id" 2>/dev/null || true
  pkill -x pcb-ui 2>/dev/null || true
  if ((rc != 0)); then
    shot failure
    tail -n 40 "$PCB_STATE_DIR/logs/pcb-ui.log" "$work"/*.err 2>/dev/null >&2 || true
    log show --last 3m --style compact --predicate 'process == "pcb-ui"' 2>/dev/null | tail -n 20 >&2 || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

if [[ -n ${SOFTGL:-} ]]; then
  preload=$work/softgl.dylib
  clang -dynamiclib -framework Cocoa -o "$preload" "$here/softgl.m" || die "softgl.m does not compile"
  envs+=(--env "DYLD_INSERT_LIBRARIES=$preload")
fi

shot() { [[ -z ${SHOTS:-} ]] || { mkdir -p "$SHOTS"; screencapture -x "$SHOTS/$1.png" || true; }; }

# until_true SECONDS WHAT CMD...: waits for CMD to succeed.
until_true() {
  local n=$(($1 * 4)) what=$2 i
  shift 2
  for ((i = 0; i < n; i++)); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 0.25
  done
  die "$what: not within $((n / 4)) s"
}
serves() { "$pcb" status --daemon --json; }
gone() { ! pgrep -x pcb-ui; }
# windows: how many windows of pcb-ui's main kind (layer 0) are on the screen.
windows() {
  osascript -l JavaScript -e '
    ObjC.import("CoreGraphics"); ObjC.import("Foundation");
    const all = ObjC.deepUnwrap(ObjC.castRefToObject($.CGWindowListCopyWindowInfo($.kCGWindowListOptionOnScreenOnly, 0)));
    all.filter(w => w.kCGWindowOwnerName === "pcb-ui" && w.kCGWindowLayer === 0 && w.kCGWindowBounds.Width > 100).length'
}
has_window() { [[ $(windows) -ge 1 ]]; }
no_window() { [[ $(windows) == 0 ]]; }

# --- the bundle
plist=$app/Contents/Info.plist
plutil -lint "$plist" >/dev/null
got=$(plutil -extract CFBundleIdentifier raw "$plist")
[[ $got == "$id" ]] || die "bundle identifier $got, want $id"
codesign --verify --strict "$app" || die "the signature does not verify"
min=$(plutil -extract LSMinimumSystemVersion raw "$plist")
built=$(otool -l "$exe" | awk '$1 == "minos" {print $2; exit}')
[[ $built == "$min" ]] || die "the binary needs macOS $built, Info.plist says $min"
got=$("$exe" --version)
[[ $got == "pcb-ui $version "* ]] || die "--version prints '$got', want $version"
iconutil -c iconset -o "$work/icon.iconset" "$app/Contents/Resources/pcb-ui.icns" || die "macOS does not read the icon"
ok "bundle: $id, macOS $min, signed, prints $version"

# --- opened by a person: the window shows, the bridge serves
open "${envs[@]}" "$app"
until_true 40 "the bridge in pcb-ui answers pcb" serves
until_true 20 "the window opens" has_window
sleep 1
shot window
ok "open: the window shows and the bridge answers"

# --- a new state seals with the login keychain, not the key file
grep -q '"sealer":"secret-service"' "$PCB_STATE_DIR/layout.json" ||
  die "the state does not use the keychain: $(cat "$PCB_STATE_DIR/layout.json" "$PCB_STATE_DIR/sealer-choice.json" 2>&1)"
ok "sealer: the login keychain"

# --- a second open reaches the same process
pid=$(pgrep -x pcb-ui)
open "$app"
sleep 2
[[ $(pgrep -x pcb-ui) == "$pid" ]] || die "opening it again started another pcb-ui"
ok "open again: the same process"

# --- macOS asks it to quit (the Dock, a logout): it agrees and drains
osascript -e "tell application id \"$id\" to quit" || die "macOS was refused the quit: a logout would stop there"
until_true 15 "pcb-ui ends after a quit" gone
grep -qi 'panic' "$PCB_STATE_DIR/logs/pcb-ui.log" && die "a panic in pcb-ui.log"
ok "quit: agreed and ended"

# --- started by launchd at login: menu bar only, then reopened
agent=$work/$id.plist
cat >"$agent" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>$id</string>
<key>ProgramArguments</key><array><string>$exe</string><string>--background</string></array>
<key>EnvironmentVariables</key><dict>
<key>PCB_CONFIG_DIR</key><string>$PCB_CONFIG_DIR</string><key>PCB_STATE_DIR</key><string>$PCB_STATE_DIR</string>
<key>PCB_UPDATE_CHECK</key><string>off</string><key>PCB_CRASH_REPORTS</key><string>never</string>${preload:+<key>DYLD_INSERT_LIBRARIES</key><string>$preload</string>}</dict>
<key>RunAtLoad</key><true/><key>LimitLoadToSessionType</key><string>Aqua</string><key>ProcessType</key><string>Interactive</string>
<key>StandardErrorPath</key><string>$work/agent.err</string>
</dict></plist>
P
launchctl bootstrap "$domain" "$agent" || die "launchd refused the agent"
until_true 40 "the bridge started by launchd answers pcb" serves
sleep 2
no_window || die "--background opened a window"
shot background
ok "launchd: serves from the menu bar, no window"

open "$app"
until_true 10 "opening the app shows the hidden window" has_window
shot reopened
ok "reopen: the hidden window shows"

launchctl bootout "$domain/$id" || true
until_true 15 "pcb-ui ends when launchd stops it (a logout)" gone
[[ ! -e $PCB_STATE_DIR/pcb.sock ]] || die "pcb.sock survived: pcb-ui did not drain"
ok "launchd stop: ended, drained"
echo PASS
