#!/usr/bin/env bash
# Pull the latest code from GitHub and redeploy an app, or homebase itself, on
# a Linux host. (scripts/update.ps1 is the same thing for Windows.)
#
#     ~/projects/homebase/scripts/update.sh sentinel
#     ~/projects/homebase/scripts/update.sh homebase
#
# or from the Mac: make update APP=sentinel HOST=<ssh name>
#
# An app: git pull in its source.repo_dir, then, with the app stopped, run
# source.build and start it again. If the build fails, the app is started
# anyway: the old version beats none.
#
# homebase: build a new binary, check it against deploy/homebase.linux.json,
# and only then swap both in and restart. If the new one doesn't come up, the
# previous binary and config are put back.
set -euo pipefail

dir=${HOMEBASE_DIR:-$HOME/apps/homebase}
url=http://127.0.0.1:${HOMEBASE_PORT:-8090}
# The same folders the service looks in: ssh host 'command' doesn't read ~/.profile.
export PATH="$HOME/.local/bin:$HOME/.cargo/bin:$HOME/.dotnet:$HOME/go/bin:/usr/local/go/bin:$PATH:/snap/bin"
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}

# Everything is in functions, called on the last line: bash reads a script as
# it runs it, and the git pull below may replace this very file.
main() {
    [ $# -eq 1 ] || die "usage: update.sh <app name, or homebase>"
    if [ "$1" = homebase ]; then update_homebase; else update_app "$1"; fi
}

pull() {
    local before after
    echo "Pulling $1"
    before=$(git -C "$1" rev-parse --short HEAD)
    git -C "$1" pull --ff-only --quiet
    after=$(git -C "$1" rev-parse --short HEAD)
    if [ "$before" = "$after" ]; then
        echo "  already up to date ($after)"
    else
        echo "  $before -> $after"
        git -C "$1" --no-pager log --format='    %h %s' "$before..$after"
    fi
}

update_homebase() {
    local repo config
    repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
    config=$repo/deploy/homebase.linux.json
    pull "$repo"

    echo "Building homebase"
    go build -C "$repo" -trimpath -o "$dir/homebase.new" .

    # Check from the live folder: relative paths in the config mean that one.
    echo "Checking the new build and config"
    cp "$config" "$dir/homebase.json.new"
    if ! "$dir/homebase.new" -check -config "$dir/homebase.json.new"; then
        rm -f "$dir/homebase.new" "$dir/homebase.json.new"
        die "check failed; homebase was not changed."
    fi

    echo "Swapping in the new version (apps restart with it)"
    cp -p "$dir/homebase" "$dir/homebase.previous"
    cp -p "$dir/homebase.json" "$dir/homebase.json.previous"
    # Renames, so the running binary is never written to.
    mv "$dir/homebase.new" "$dir/homebase"
    mv "$dir/homebase.json.new" "$dir/homebase.json"
    cp "$repo/deploy/homebase.service" "$HOME/.config/systemd/user/"
    systemctl --user daemon-reload
    systemctl --user restart homebase || true
    if answers; then
        echo "homebase is back:"
        states
        return
    fi

    journalctl --user -u homebase -n 15 --no-pager >&2 || true
    echo "The new version didn't answer (its log is above). Putting the previous one back." >&2
    cp -p "$dir/homebase.previous" "$dir/homebase.new" && mv "$dir/homebase.new" "$dir/homebase"
    cp -p "$dir/homebase.json.previous" "$dir/homebase.json"
    systemctl --user restart homebase || true
    answers || die "the previous version doesn't answer either. See: journalctl --user -u homebase"
    die "rolled back: the previous version is running."
}

update_app() {
    local app=$1 src=() built=no state
    # homebase reads its own config and prints the repo, then the build command.
    "$dir/homebase" -config "$dir/homebase.json" -source "$app" >"$tmp"
    mapfile -d '' src <"$tmp"

    pull "${src[0]}"
    echo "Stopping $app"
    tell "$app" stop
    wait_for "$app" stopped crashed >/dev/null

    echo "Building: ${src[*]:1}"
    if (cd "${src[0]}" && "${src[@]:1}"); then built=yes; fi

    echo "Starting $app"
    tell "$app" start
    state=$(wait_for "$app" running crashed backoff)
    [ "$state" = running ] || die "$app is '$state' after the update. Check its logs on the dashboard."
    [ "$built" = yes ] || die "the build failed, so $app is still on the previous version."
    echo "$app updated and running."
}

# The same endpoint the dashboard's buttons use (the header is its CSRF check).
tell() {
    curl -fsS -X POST -H 'X-Homebase: 1' "$url/api/apps/$1/$2" >/dev/null || die "homebase wouldn't $2 $1 (is it running, and was $1 started by it?)"
}

states() {
    curl -fsS "$url/api/status" | python3 -c '
import json, sys
for a in json.load(sys.stdin)["apps"]: print("  %-14s %s" % (a["name"], a["state"]))'
}

# wait_for <app> <state>...: prints the state once it's one of those.
wait_for() {
    local app=$1 now want i
    shift
    for i in $(seq 240); do
        now=$(states | awk -v a="$app" '$1 == a { print $2 }')
        for want in "$@"; do
            if [ "$now" = "$want" ]; then echo "$now"; return; fi
        done
        sleep 0.5
    done
    die "$app didn't reach '$*' within 2 minutes (it's '$now')"
}

answers() {
    local i
    for i in $(seq 30); do
        curl -fsS "$url/api/status" >/dev/null 2>&1 && return
        sleep 1
    done
    return 1
}

die() { echo "update: $*" >&2; exit 1; }

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
main "$@"; exit
