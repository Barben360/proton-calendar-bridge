#!/usr/bin/env bash
# Installs the release files with install.sh and runs the installed pcb.
# Meant for macOS (CI's macos job, release.yml), written for bash 3.2:
# no GNU-only tool. DIR holds the files flat: pcb_<os>_<arch>.tar.gz (os from
# uname, darwin on a Mac), install.sh and checksums.txt. The script lays them
# out as download/TAG/ in a temp dir, points PCB_INSTALL_BASE_URL at it
# (file://), installs under a temp prefix with a temp HOME, and checks that
# `pcb version --json` reports TAG, that on a Mac ~/Applications/pcb-ui.app is
# signed and reports it too, and that `pcb doctor --json` a platform result
# (ok or warn) whose message starts with <os>/<arch> (darwin/arm64: runs,
# tested in CI only, on a Mac); doctor's own exit code is tolerated. Uses jq when found, grep otherwise. Prints PASS last.
# Usage: scripts/release/macos-smoke.sh DIR TAG
set -euo pipefail

die() { echo "macos-smoke.sh: $*" >&2; exit 1; }

(($# == 2)) || die "usage: macos-smoke.sh DIR TAG"
dir=$1 tag=$2
[[ -d $dir ]] || die "no directory $dir"
dir=$(cd "$dir" && pwd)

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) die "unsupported machine $(uname -m)" ;;
esac
archive=pcb_${os}_${arch}.tar.gz
for f in "$archive" install.sh checksums.txt; do
  [[ -f $dir/$f ]] || die "missing $dir/$f"
done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/rel/download/$tag" "$work/home"
cp "$dir/$archive" "$dir/install.sh" "$dir/checksums.txt" "$work/rel/download/$tag/"

# A temp HOME and no token: no real gh login can switch the attestation check on.
env -u GH_TOKEN -u GITHUB_TOKEN HOME="$work/home" \
  PCB_INSTALL_BASE_URL="file://$work/rel" \
  sh "$dir/install.sh" --version "$tag" --prefix "$work/prefix" --no-desktop
pcb=$work/prefix/bin/pcb
[[ -x $pcb ]] || die "install.sh left no $pcb"
if [[ $os == darwin ]]; then
  app=$work/home/Applications/pcb-ui.app
  codesign --verify --strict "$app" || die "install.sh left no $app with a whole signature"
  got=$("$app/Contents/MacOS/pcb-ui" --version)
  [[ $got == "pcb-ui $tag "* ]] || die "pcb-ui --version prints '$got', want '$tag'"
fi

version_json=$(env HOME="$work/home" "$pcb" version --json)
# doctor exits 10 or 20 when a check errors (a fresh HOME may): the envelope
# is still printed and still required below.
doctor_rc=0
# PCB_UPDATE_CHECK=off: a release run never asks github.com (the tag is a
# clean version, which doctor would check).
doctor_json=$(env HOME="$work/home" PCB_UPDATE_CHECK=off "$pcb" doctor --json) || doctor_rc=$?

if command -v jq >/dev/null 2>&1; then
  got=$(jq -r '.data.version' <<<"$version_json")
  cmd=$(jq -r '.command' <<<"$doctor_json")
  plat=$(jq -r '[.data.results[] | select(.name == "platform")] | first | .message // ""' <<<"$doctor_json")
  pstatus=$(jq -r '[.data.results[] | select(.name == "platform")] | first | .status // ""' <<<"$doctor_json")
else
  got=$(sed -n 's/^ *"version": *"\([^"]*\)".*/\1/p' <<<"$version_json" | head -n 1)
  cmd=$(sed -n 's/^ *"command": *"\([^"]*\)".*/\1/p' <<<"$doctor_json" | head -n 1)
  plat=$(grep -A 2 '"name": *"platform"' <<<"$doctor_json" | sed -n 's/^ *"message": *"\([^"]*\)".*/\1/p' | head -n 1)
  pstatus=$(grep -A 2 '"name": *"platform"' <<<"$doctor_json" | sed -n 's/^ *"status": *"\([^"]*\)".*/\1/p' | head -n 1)
fi

[[ $got == "$tag" ]] || die "pcb version reports '$got', want '$tag'"
[[ $cmd == doctor ]] || die "pcb doctor --json (exit $doctor_rc) has command '$cmd', want doctor"
# The message is GOOS/GOARCH, plus ": runs, …" off Linux.
[[ $plat == "$os/$arch" || $plat == "$os/$arch:"* ]] || die "doctor platform is '$plat', want '$os/$arch'"
[[ $pstatus == ok || $pstatus == warn ]] || die "doctor platform status is '$pstatus', want ok or warn"
echo PASS
