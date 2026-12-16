#!/usr/bin/env bash
# One-time setup on a Linux host: builds homebase, runs it at boot, and lets
# Tailscale reach it. Run it from a clone, as yourself (not with sudo):
#
#     git clone https://github.com/MasonKimball05/homebase.git ~/projects/homebase
#     ~/projects/homebase/scripts/install-linux.sh
#
# It will:
#   1. Build homebase into ~/apps/homebase, with deploy/homebase.linux.json as
#      its config (an existing config there is kept).
#   2. Install the systemd user service (deploy/homebase.service).
#   3. With sudo: let it run without you logged in, and, if the ufw firewall is
#      on, allow connections that come in through Tailscale.
#   4. Start it.
#   5. If the machine has a desktop, add the Homebase app to its app menu.
#
# Safe to run again. See docs/linux.md.
set -euo pipefail

main() {
    local repo dir port
    repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
    dir=$HOME/apps/homebase
    port=${HOMEBASE_PORT:-8090}
    export PATH="$HOME/.local/bin:$HOME/go/bin:/usr/local/go/bin:$PATH:/snap/bin"

    [ "$(id -u)" -ne 0 ] || die "run this as yourself, not root. It asks for sudo when it needs it."
    local missing=()
    for c in go git curl python3 ps pgrep systemctl sudo; do
        command -v "$c" >/dev/null || missing+=("$c")
    done
    [ ${#missing[@]} -eq 0 ] || die "missing: ${missing[*]}. Get Go from https://go.dev/doc/install; the rest on Ubuntu: sudo apt install git curl python3 procps"

    say "Building homebase"
    mkdir -p "$dir"
    go build -C "$repo" -trimpath -buildvcs=false -o "$dir/homebase.new" .
    if [ ! -e "$dir/homebase.json" ]; then
        cp "$repo/deploy/homebase.linux.json" "$dir/homebase.json"
    else
        echo "Keeping the config that's already in $dir."
    fi
    if [ ! -e "$dir/homebase.env" ]; then
        (umask 077 && echo '# NTFY_URL=https://ntfy.sh/your-long-random-topic   (phone alerts, see the README)' >"$dir/homebase.env")
    fi
    "$dir/homebase.new" -check -config "$dir/homebase.json" || die "fix the config problems above, then run this again."
    mv "$dir/homebase.new" "$dir/homebase" # a rename: fine even while the old one runs

    say "Installing the service"
    mkdir -p "$HOME/.config/systemd/user"
    cp "$repo/deploy/homebase.service" "$HOME/.config/systemd/user/"
    # "Linger" keeps your user services running with nobody logged in, from boot.
    sudo loginctl enable-linger "$(id -un)"
    # Over SSH on a fresh machine this can be unset until the next login.
    export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
    local i
    for i in $(seq 20); do
        [ -S "$XDG_RUNTIME_DIR/systemd/private" ] && break
        sleep 0.5 # linger has just started your systemd; give it a moment
    done
    systemctl --user daemon-reload
    systemctl --user enable homebase
    systemctl --user restart homebase

    firewall "$port"

    # Desktops list their login sessions here; a server has neither folder.
    if compgen -G '/usr/share/wayland-sessions/*.desktop' >/dev/null || compgen -G '/usr/share/xsessions/*.desktop' >/dev/null; then
        say "Adding the Homebase app"
        "$repo/scripts/install-linux-app.sh" || echo "The app wasn't added; homebase itself is fine. Try scripts/install-linux-app.sh again later."
    fi

    for i in $(seq 30); do
        if curl -fsS "http://127.0.0.1:$port/api/status" >/dev/null 2>&1; then
            say "homebase is up: http://$(hostname):$port/ (from your other Tailscale machines)"
            return
        fi
        sleep 1
    done
    journalctl --user -u homebase -n 20 --no-pager || true
    die "homebase didn't answer on port $port. Its log is above."
}

# The dashboard has no login: anyone who can reach it can stop your apps. So
# only Tailscale should get through, and a firewall is what ensures that.
firewall() {
    say "Firewall"
    if command -v ufw >/dev/null && sudo ufw status | grep -q '^Status: active'; then
        sudo ufw allow in on tailscale0 comment 'Tailscale: homebase and its apps'
        return
    fi
    cat <<MSG
WARNING: no active ufw firewall, so anyone on your home network can open the
dashboard (port $1) and your apps. To allow only Tailscale, plus SSH:

    sudo ufw allow 22/tcp
    sudo ufw allow in on tailscale0
    sudo ufw enable
MSG
}

say() { printf '\n== %s\n' "$*"; }
die() { printf 'install-linux: %s\n' "$*" >&2; exit 1; }

main "$@"
