#!/usr/bin/env bash
# Runs homebase on a Mac, so it can stand in for another machine's apps while
# that one is away (README, Standing in). Run it from a clone, as yourself:
#
#     scripts/install-mac.sh
#
# It will:
#   1. Build homebase into ~/apps/homebase, with deploy/homebase.mac.json as
#      its config (an existing config there is kept).
#   2. Start it, now and whenever you log in.
#
# Safe to run again. To remove it: scripts/install-mac.sh --remove
# (that keeps ~/apps/homebase, which may hold data from standing in).
set -euo pipefail

label=com.masonkimball.homebase-server

main() {
    local repo dir plist
    repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
    dir=$HOME/apps/homebase
    plist=$HOME/Library/LaunchAgents/$label.plist
    export PATH="$PATH:/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin"

    [ "$(uname)" = Darwin ] || die "this one is for a Mac. On Linux use scripts/install-linux.sh."
    [ "$(id -u)" -ne 0 ] || die "run this as yourself, without sudo."

    if [ "${1:-}" = --remove ]; then
        launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
        rm -f "$plist"
        echo "Homebase no longer runs on this Mac. Its files are still in $dir."
        return
    fi

    local c missing=()
    for c in go python3 tailscale; do
        command -v "$c" >/dev/null || missing+=("$c")
    done
    [ ${#missing[@]} -eq 0 ] || die "missing: ${missing[*]}"

    say "Building homebase"
    mkdir -p "$dir/logs"
    go build -C "$repo" -trimpath -buildvcs=false -o "$dir/homebase.new" .
    if [ ! -e "$dir/homebase.json" ]; then
        cp "$repo/deploy/homebase.mac.json" "$dir/homebase.json"
    else
        echo "Keeping the config that's already in $dir."
    fi
    if [ ! -e "$dir/peers.env" ]; then
        (umask 077 && echo "PEER_TOKEN=$(openssl rand -hex 24)" >"$dir/peers.env")
        echo "Made a new token in $dir/peers.env. The other machine's peers.env needs the same line."
    fi
    if [ ! -e "$dir/homebase.env" ]; then
        (umask 077 && echo '# NTFY_URL=https://ntfy.sh/your-long-random-topic   (phone alerts, see the README)' >"$dir/homebase.env")
    fi
    "$dir/homebase.new" -check -config "$dir/homebase.json" || die "fix the config problems above, then run this again."
    mv "$dir/homebase.new" "$dir/homebase"

    say "Starting it"
    mkdir -p "$(dirname "$plist")"
    # ExitTimeOut: it stops the apps cleanly before it goes.
    cat >"$plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>$label</string>
  <key>ProgramArguments</key><array>
    <string>$dir/homebase</string><string>-config</string><string>$dir/homebase.json</string>
  </array>
  <key>WorkingDirectory</key><string>$dir</string>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ExitTimeOut</key><integer>60</integer>
  <key>StandardErrorPath</key><string>$dir/logs/launchd.log</string>
</dict></plist>
PLIST
    launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
    local i
    for i in $(seq 70); do # it's gone once its apps have stopped
        launchctl print "gui/$(id -u)/$label" >/dev/null 2>&1 || break
        sleep 1
    done
    launchctl bootstrap "gui/$(id -u)" "$plist"

    for i in $(seq 20); do
        if curl -fsS -o /dev/null http://127.0.0.1:8090/api/status 2>/dev/null; then
            say "Homebase is running: http://localhost:8090/"
            echo "In the Homebase app, add a machine with the address localhost:8090 to see it there."
            return
        fi
        sleep 0.5
    done
    die "it didn't start. See $dir/logs/launchd.log and $dir/logs/homebase.log."
}

say() { printf '\n== %s\n' "$*"; }
die() { printf 'homebase: %s\n' "$*" >&2; exit 1; }

main "$@"
