#!/usr/bin/env bash
set -euo pipefail

DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/sentra"
CONFIG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/sentra"
CA_ANCHOR="/etc/pki/ca-trust/source/anchors/sentra-root-ca.crt"
DESKTOP_ENTRY="${XDG_DATA_HOME:-$HOME/.local/share}/applications/id.sentra.DevSuite.desktop"
ICON_ENTRY="${XDG_DATA_HOME:-$HOME/.local/share}/icons/hicolor/scalable/apps/id.sentra.DevSuite.svg"

echo "Stopping running Sentra processes and managed workers..."
pkill -x sentra 2>/dev/null || true

if [[ -d "$DATA_DIR/sockets" ]]; then
    for pidfile in "$DATA_DIR/sockets"/*.pid; do
        if [[ -f "$pidfile" ]]; then
            pid=$(cat "$pidfile" 2>/dev/null || true)
            if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
                kill -TERM "$pid" 2>/dev/null || true
            fi
        fi
    done
fi

if [[ -f "$CA_ANCHOR" ]]; then
    echo "Removing Sentra Local Root CA from system trust store..."
    sudo rm -f "$CA_ANCHOR"
    sudo update-ca-trust
fi

if grep -q "# BEGIN SENTRA MANAGED HOSTS" /etc/hosts 2>/dev/null; then
    echo "Cleaning Sentra entries from /etc/hosts..."
    sudo sed -i '/# BEGIN SENTRA MANAGED HOSTS/,/# END SENTRA MANAGED HOSTS/d' /etc/hosts
fi

echo "Removing Sentra XDG data and configuration directories..."
rm -rf "$DATA_DIR" "$CONFIG_DIR"
rm -f "$DESKTOP_ENTRY" "$ICON_ENTRY"

echo "Sentra has been cleanly uninstalled. Your ~/WebProjects directory was preserved."