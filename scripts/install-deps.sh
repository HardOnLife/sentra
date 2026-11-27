#!/usr/bin/env bash
set -euo pipefail

echo "Installing Fedora Workstation build and runtime dependencies for Sentra..."

sudo dnf install -y \
    golang \
    gcc \
    pkg-config \
    gtk4-devel \
    libadwaita-devel \
    gtk4 \
    libadwaita \
    polkit \
    ca-certificates \
    zstd \
    mariadb-server

echo "All Fedora system dependencies are installed."