# Sentra

**Lightweight, Native Local Web Development Suite for Fedora Workstation**

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform: Fedora Workstation](https://img.shields.io/badge/Platform-Fedora%20Workstation-51a2da.svg)](https://fedoraproject.org/)
[![Built With: Go & GTK4/Libadwaita](https://img.shields.io/badge/Built%20With-Go%20%2B%20GTK4%2FLibadwaita-00add8.svg)](https://golang.org/)

Sentra is a fast, low-memory local web development environment built natively in **Go** and **GTK4 / Libadwaita** for Fedora Linux. Designed as a zero-bloat alternative to Laragon, Laravel Herd, and XAMPP, Sentra manages multi-version PHP, Node.js, Composer, Auto-HTTPS (`*.test`), SQLite, MariaDB, Valkey/Redis, and a local SMTP Mail Catcher inside isolated XDG user directories—consuming **0 MB of background RAM** when closed.

---

## Why Sentra?

| Feature | Sentra | XAMPP | Docker Desktop |
| :--- | :--- | :--- | :--- |
| **Idle RAM Footprint** | **~35–45 MB** (0 MB when closed) | ~180–300 MB | ~1.5–3 GB |
| **UI Toolkit** | Native GTK4 / Libadwaita | Legacy Qt / Control Panel | Electron / Web |
| **Auto-HTTPS (`*.test`)** | Built-in Local Root CA | Manual OpenSSL setup | Manual reverse proxy |
| **Multi-PHP Versions** | Side-by-side (`php-8.4`, etc.) | Single version per install | Heavy per-container images |
| **Database Snapshots** | Built-in `.sql.zst` Time-Machine | Manual `mysqldump` | Manual volume backups |
| **Mail Catcher** | Built-in SMTP (`127.0.0.1:1025`) | External tool required | Extra container required |
| **Clean Uninstall** | Preserves `~/WebProjects` | Leaves system files | Leaves orphaned volumes |

---

## Key Features

- **Native GNOME / Libadwaita Interface:** Adaptive sidebar navigation, system dark/light theme support, toast notifications, and keyboard shortcuts (`Ctrl+1` through `Ctrl+6`, `F5` to refresh).
- **On-Demand Runtime Manager:** Download and run multiple PHP-FPM channels, Composer, and Node.js versions directly inside `~/.local/share/sentra/runtimes/` without touching system packages. Idle PHP-FPM workers automatically sleep after inactivity.
- **Zero-Config Reverse Proxy & Auto-HTTPS:** Automatically discovers folders inside `~/WebProjects`, issues locally trusted TLS certificates via Fedora's `update-ca-trust`, and synchronizes `*.test` domains in `/etc/hosts` via PolicyKit (`pkexec`).
- **Isolated Database & Cache Engines:**
  - **Embedded SQLite:** Instant file-based project databases inside each project's `database/` directory.
  - **Isolated MariaDB (`127.0.0.1:3306`):** User-space MariaDB daemon with automatic idle sleep.
  - **Isolated Valkey / Redis (`127.0.0.1:6379`):** On-demand in-memory cache and queue server with one-click `FLUSHALL`.
- **Built-in Web Database Studio (`https://db.test:8443`):** Offline single-file database inspector to browse schemas, inspect table structures, and run SQL queries across both MariaDB and SQLite.
- **Database Time-Machine:** Create compressed `.sql.zst` snapshots before running migrations and restore them atomically with one click.
- **Local SMTP Mail Catcher (`127.0.0.1:1025`):** Captures outgoing application emails locally with HTML and plain-text inspection.
- **Developer Productivity Tools:**
  - **Terminal CLI Shims (`fish` & `bash`):** Exposes `php`, `composer`, `node`, `npm`, and `npx` in `~/.local/share/sentra/bin`.
  - **One-Click `.env` Auto-Wiring:** Configures `APP_URL`, `DB_*`, `REDIS_*`, and `MAIL_*` safely without overwriting `APP_KEY`.
  - **One-Click Project Terminal:** Opens your Fedora terminal directly inside any project directory.
  - **Live Log Inspector:** Tail and clear `PHP-FPM`, `MariaDB`, and `Valkey` logs directly from the GUI.

---

## Installation

### Option 1: Install via Fedora COPR (Recommended)

```bash
sudo dnf copr enable HardOnLife/sentra
sudo dnf install sentra
```

*(Optional)* Install MariaDB and Valkey binaries for on-demand database and cache engines:

```bash
sudo dnf install mariadb-server valkey
```

### Option 2: Build from Source on Fedora Workstation

#### 1. Install Build Dependencies

```bash
sudo dnf install -y golang gtk4-devel libadwaita-devel openssl
sudo dnf install -y mariadb-server valkey   # Optional database/cache engines
```

#### 2. Clone and Install

```bash
git clone https://github.com/HardOnLife/sentra.git
cd sentra
make install
```

#### 3. Enable Terminal CLI Shims (`fish` & `bash`)

```bash
sentra --install-shims
```

---

## Quick Start

1. **Launch Sentra** from the GNOME Application Grid or by running `sentra` in your terminal.
2. **Install Runtimes:** Open **Runtimes** (`Ctrl+2`) and install your desired PHP, Composer, and Node.js channels.
3. **Trust Local Root CA:** Open **Settings** (`Ctrl+6`) and click **Trust Root CA** so browsers trust `https://*.test:8443` without warnings.
4. **Create a Project:** Open **Projects** (`Ctrl+1`), click **`+`**, and create a site (e.g. `demo` -> `https://demo.test:8443`).
5. **Auto-Wire `.env`:** In **Settings** (`Ctrl+6`), select your project and click **Wire .env** to automatically configure `APP_URL`, database credentials, Valkey/Redis, and local SMTP (`127.0.0.1:1025`).

---

## CLI Usage

```text
sentra                               Launch the GNOME desktop interface
sentra --install-desktop             Install binary to ~/.local/bin and register GNOME app icon
sentra --install-shims               Generate CLI shims in ~/.local/share/sentra/bin (fish & bash)
sentra --wire-env <project> [engine] Auto-configure project .env (sqlite or mariadb)
sentra --status                      Display configured paths, ports, and runtime status
sentra --check-updates               Query upstream PHP, Composer, and Node.js releases
sentra --uninstall-runtime <channel> Cleanly remove a specific runtime slot
sentra --uninstall                   Stop workers, clean system trust & /etc/hosts, remove XDG data
sentra --version                     Display version information
sentra --help                        Display this help message
```

---

## Storage Layout (XDG Base Directory Compliant)

Sentra keeps your Fedora root filesystem clean by storing all runtime data inside standard XDG directories:

- **Configuration:** `~/.config/sentra/config.toml`
- **State & Mail SQLite DB:** `~/.local/share/sentra/sentra.db`
- **Runtimes:** `~/.local/share/sentra/runtimes/`
- **CLI Shims:** `~/.local/share/sentra/bin/`
- **Database Data:** `~/.local/share/sentra/db-data/`
- **Snapshots:** `~/.local/share/sentra/snapshots/`
- **TLS Root CA & Certs:** `~/.local/share/sentra/certs/`
- **Logs & Sockets:** `~/.local/share/sentra/logs/` & `~/.local/share/sentra/sockets/`
- **Projects Workspace:** `~/WebProjects/` *(never deleted on uninstall)*

---

## License

Released under the [MIT License](LICENSE). Copyright (c) 2026 Abdullah Syuja'.