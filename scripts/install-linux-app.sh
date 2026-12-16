#!/usr/bin/env bash
# Adds the Homebase app (desktop/linux) to your app menu, for a Linux host with
# a desktop. install-linux.sh runs this when the machine has one, and update.sh
# when the app is already installed; it's safe to run by itself too.
set -euo pipefail

main() {
    local src id=io.github.masonkimball05.Homebase data=${XDG_DATA_HOME:-$HOME/.local/share}
    src=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
    if ! has_libraries; then
        command -v apt-get >/dev/null || die "the app needs GTK 4, libadwaita and WebKitGTK 6.0 for Python (PyGObject)."
        sudo apt-get install -y python3-gi gir1.2-gtk-4.0 gir1.2-adw-1 gir1.2-webkit-6.0
        has_libraries || die "its libraries are installed but don't load (it needs WebKitGTK 6.0)."
    fi
    install -D -m 755 "$src/desktop/linux/homebase-app" "$HOME/apps/homebase/homebase-app"
    install -D -m 644 "$src/internal/web/static/icon.svg" "$data/icons/hicolor/scalable/apps/$id.svg"
    mkdir -p "$data/applications"
    sed "s|@HOME@|$HOME|" "$src/desktop/linux/homebase.desktop" >"$data/applications/$id.desktop"
    echo "Homebase is in your app menu."
}

has_libraries() {
    /usr/bin/python3 - 2>/dev/null <<'PY'
import gi
for lib, version in ("Gtk", "4.0"), ("Adw", "1"), ("WebKit", "6.0"):
    gi.require_version(lib, version)
PY
}

die() { printf 'install-linux-app: %s\n' "$*" >&2; exit 1; }

main "$@"
