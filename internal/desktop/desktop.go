package desktop

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

const desktopEntryContent = `[Desktop Entry]
Version=1.0
Type=Application
Name=Sentra
GenericName=Local Web Development Suite
Comment=Integrated PHP, Node.js, Auto-HTTPS, MariaDB, and SMTP environment for Fedora Workstation
Exec=%s
Icon=id.sentra.DevSuite
Terminal=false
Categories=Development;WebDevelopment;
Keywords=php;mariadb;sqlite;smtp;local;server;laravel;
StartupNotify=true
StartupWMClass=id.sentra.DevSuite
`

const appIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="128" height="128" viewBox="0 0 128 128">
  <defs>
    <linearGradient id="bgGrad" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#1c71d8"/>
      <stop offset="100%" stop-color="#1a5fb4"/>
    </linearGradient>
    <linearGradient id="accentGrad" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#62a0ea"/>
      <stop offset="100%" stop-color="#99c1f1"/>
    </linearGradient>
  </defs>
  <rect x="12" y="12" width="104" height="104" rx="24" fill="url(#bgGrad)"/>
  <rect x="12" y="14" width="104" height="102" rx="24" fill="none" stroke="#ffffff" stroke-opacity="0.18" stroke-width="2"/>
  <rect x="28" y="32" width="72" height="26" rx="7" fill="#ffffff" fill-opacity="0.95"/>
  <circle cx="41" cy="45" r="4.5" fill="#2ec27e"/>
  <rect x="52" y="42" width="36" height="6" rx="3" fill="#1a5fb4" fill-opacity="0.35"/>
  <rect x="28" y="70" width="72" height="26" rx="7" fill="url(#accentGrad)" fill-opacity="0.28" stroke="#ffffff" stroke-opacity="0.45" stroke-width="1.5"/>
  <circle cx="41" cy="83" r="4.5" fill="#f6d32d"/>
  <path d="M54 78 L63 83 L54 88" fill="none" stroke="#ffffff" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"/>
  <line x1="68" y1="88" x2="86" y2="88" stroke="#ffffff" stroke-width="3" stroke-linecap="round"/>
</svg>
`

const systemdUserUnit = `[Unit]
Description=Sentra Local Web Development Suite
After=graphical-session.target network.target

[Service]
Type=simple
ExecStart=%s
Restart=on-failure
RestartSec=3
Environment=GDK_BACKEND=wayland,x11

[Install]
WantedBy=graphical-session.target
`

// InstallUserDesktop installs the Sentra binary, GNOME .desktop launcher, SVG icon, and systemd user unit.
func InstallUserDesktop() error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve user home directory: %w", err)
	}

	execPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve current executable path: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(execPath); evalErr == nil {
		execPath = resolved
	}

	localBinDir := filepath.Join(homeDir, ".local", "bin")
	appsDir := filepath.Join(homeDir, ".local", "share", "applications")
	iconsDir := filepath.Join(homeDir, ".local", "share", "icons", "hicolor", "scalable", "apps")
	systemdDir := filepath.Join(homeDir, ".config", "systemd", "user")

	for _, dir := range []string{localBinDir, appsDir, iconsDir, systemdDir} {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return fmt.Errorf("create directory %s: %w", dir, mkErr)
		}
	}

	targetBin := filepath.Join(localBinDir, "sentra")
	if execPath != targetBin {
		if copyErr := copyExecutable(execPath, targetBin); copyErr != nil {
			return copyErr
		}
	}

	iconPath := filepath.Join(iconsDir, "id.sentra.DevSuite.svg")
	if writeErr := os.WriteFile(iconPath, []byte(appIconSVG), 0o644); writeErr != nil {
		return fmt.Errorf("write application icon: %w", writeErr)
	}

	desktopPath := filepath.Join(appsDir, "id.sentra.DevSuite.desktop")
	desktopBody := fmt.Sprintf(desktopEntryContent, targetBin)
	if writeErr := os.WriteFile(desktopPath, []byte(desktopBody), 0o644); writeErr != nil {
		return fmt.Errorf("write desktop entry: %w", writeErr)
	}

	unitPath := filepath.Join(systemdDir, "sentra.service")
	unitBody := fmt.Sprintf(systemdUserUnit, targetBin)
	if writeErr := os.WriteFile(unitPath, []byte(unitBody), 0o644); writeErr != nil {
		return fmt.Errorf("write systemd user unit: %w", writeErr)
	}

	if updateApps, lookErr := exec.LookPath("update-desktop-database"); lookErr == nil {
		_ = exec.Command(updateApps, appsDir).Run()
	}
	if updateIcons, lookErr := exec.LookPath("gtk-update-icon-cache"); lookErr == nil {
		_ = exec.Command(updateIcons, "-f", "-t", filepath.Join(homeDir, ".local", "share", "icons", "hicolor")).Run()
	}
	if systemctlBin, lookErr := exec.LookPath("systemctl"); lookErr == nil {
		_ = exec.Command(systemctlBin, "--user", "daemon-reload").Run()
	}

	return nil
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open binary %s: %w", src, err)
	}
	defer in.Close()

	tmpDst := dst + ".tmp"
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("create target binary %s: %w", tmpDst, err)
	}

	if _, copyErr := io.Copy(out, in); copyErr != nil {
		_ = out.Close()
		_ = os.Remove(tmpDst)
		return fmt.Errorf("copy binary to %s: %w", dst, copyErr)
	}
	if closeErr := out.Close(); closeErr != nil {
		_ = os.Remove(tmpDst)
		return closeErr
	}
	return os.Rename(tmpDst, dst)
}