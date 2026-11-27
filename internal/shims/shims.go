package shims

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"sentra/internal/config"
	"sentra/internal/store"
)

const (
	bashBeginMarker = "# BEGIN SENTRA PATH"
	bashEndMarker   = "# END SENTRA PATH"
)

// Manager generates and executes user-space CLI shims for Sentra-managed runtimes.
type Manager struct {
	cfg   *config.Config
	store *store.Store
}

// NewManager creates a CLI shim manager.
func NewManager(cfg *config.Config, st *store.Store) *Manager {
	return &Manager{
		cfg:   cfg,
		store: st,
	}
}

// BinDir returns ~/.local/share/sentra/bin where executable shims live.
func (m *Manager) BinDir() string {
	return filepath.Join(m.cfg.Paths.DataDir, "bin")
}

// IsInstalled reports whether the primary php shim has been generated.
func (m *Manager) IsInstalled() bool {
	info, err := os.Stat(filepath.Join(m.BinDir(), "php"))
	return err == nil && !info.IsDir()
}

// Install writes wrapper scripts for php, composer, node, npm, npx, and sentra,
// and registers ~/.local/share/sentra/bin in fish and bash configurations.
func (m *Manager) Install() (string, error) {
	binDir := m.BinDir()
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return "", fmt.Errorf("create shim directory %s: %w", binDir, err)
	}

	sentraExec := m.resolveSentraBinary()

	tools := []string{"php", "composer", "node", "npm", "npx"}
	for _, tool := range tools {
		script := fmt.Sprintf("#!/bin/sh\nexec %q --exec-shim %s \"$@\"\n", sentraExec, tool)
		shimPath := filepath.Join(binDir, tool)
		if err := writeExecutableFile(shimPath, []byte(script)); err != nil {
			return "", err
		}
	}

	sentraWrapper := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", sentraExec)
	if err := writeExecutableFile(filepath.Join(binDir, "sentra"), []byte(sentraWrapper)); err != nil {
		return "", err
	}

	if err := m.configureFishPath(binDir); err != nil {
		return "", err
	}
	if err := m.configureBashPath(binDir); err != nil {
		return "", err
	}

	return binDir, nil
}

// Execute replaces the current process with the matching Sentra-managed runtime binary.
func (m *Manager) Execute(tool string, args []string) error {
	cleanTool := strings.ToLower(strings.TrimSpace(tool))
	switch cleanTool {
	case "php":
		phpBin, err := m.findPHPBinary()
		if err != nil {
			return err
		}
		argv := append([]string{phpBin}, args...)
		return syscall.Exec(phpBin, argv, os.Environ())

	case "composer":
		compBin, isPhar, err := m.findComposerBinary()
		if err != nil {
			return err
		}
		if isPhar {
			phpBin, phpErr := m.findPHPBinary()
			if phpErr != nil {
				return fmt.Errorf("composer requires an installed PHP runtime: %w", phpErr)
			}
			argv := append([]string{phpBin, compBin}, args...)
			return syscall.Exec(phpBin, argv, os.Environ())
		}
		argv := append([]string{compBin}, args...)
		return syscall.Exec(compBin, argv, os.Environ())

	case "node", "npm", "npx":
		toolBin, nodeBinDir, err := m.findNodeToolBinary(cleanTool)
		if err != nil {
			return err
		}
		env := prependPathEnv(os.Environ(), nodeBinDir)
		argv := append([]string{toolBin}, args...)
		return syscall.Exec(toolBin, argv, env)

	default:
		return fmt.Errorf("unsupported shim tool: %s", tool)
	}
}

func (m *Manager) findPHPBinary() (string, error) {
	runtimesRoot := filepath.Join(m.cfg.Paths.DataDir, "runtimes")
	var candidates []string

	if m.store != nil {
		if list, err := m.store.ListRuntimes(); err == nil {
			for _, rt := range list {
				if rt.Installed && strings.HasPrefix(rt.Channel, "php") {
					candidates = append(candidates, rt.Channel)
				}
			}
		}
	}

	// Sort descending so newest installed PHP channel (e.g. php-8.4) is selected first.
	sort.Sort(sort.Reverse(sort.StringSlice(candidates)))

	if entries, err := os.ReadDir(runtimesRoot); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "php") {
				candidates = append(candidates, entry.Name())
			}
		}
	}

	for _, channel := range candidates {
		for _, rel := range []string{
			filepath.Join(runtimesRoot, channel, "bin", "php"),
			filepath.Join(runtimesRoot, channel, "php"),
		} {
			if isExecutableFile(rel) {
				return rel, nil
			}
		}
	}

	if sysPHP, err := exec.LookPath("php"); err == nil && !strings.HasPrefix(sysPHP, m.BinDir()) {
		return sysPHP, nil
	}

	return "", fmt.Errorf("no PHP runtime installed in Sentra (open Runtimes tab to install PHP)")
}

func (m *Manager) findComposerBinary() (string, bool, error) {
	compDir := filepath.Join(m.cfg.Paths.DataDir, "runtimes", "composer")
	for _, rel := range []string{
		filepath.Join(compDir, "bin", "composer"),
		filepath.Join(compDir, "composer"),
	} {
		if isExecutableFile(rel) {
			return rel, false, nil
		}
	}

	pharPath := filepath.Join(compDir, "composer.phar")
	if info, err := os.Stat(pharPath); err == nil && !info.IsDir() {
		return pharPath, true, nil
	}

	return "", false, fmt.Errorf("Composer is not installed in Sentra (open Runtimes tab to install Composer)")
}

func (m *Manager) findNodeToolBinary(tool string) (string, string, error) {
	runtimesRoot := filepath.Join(m.cfg.Paths.DataDir, "runtimes")
	var channels []string

	if m.store != nil {
		if list, err := m.store.ListRuntimes(); err == nil {
			for _, rt := range list {
				if rt.Installed && strings.HasPrefix(rt.Channel, "node") {
					channels = append(channels, rt.Channel)
				}
			}
		}
	}

	sort.Sort(sort.Reverse(sort.StringSlice(channels)))

	if entries, err := os.ReadDir(runtimesRoot); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "node") {
				channels = append(channels, entry.Name())
			}
		}
	}

	for _, channel := range channels {
		binFolder := filepath.Join(runtimesRoot, channel, "bin")
		candidate := filepath.Join(binFolder, tool)
		if isExecutableFile(candidate) {
			return candidate, binFolder, nil
		}
	}

	return "", "", fmt.Errorf("no Node.js runtime installed in Sentra (open Runtimes tab to install Node.js)")
}

func (m *Manager) resolveSentraBinary() string {
	if homeDir, err := os.UserHomeDir(); err == nil {
		installedBin := filepath.Join(homeDir, ".local", "bin", "sentra")
		if isExecutableFile(installedBin) {
			return installedBin
		}
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil {
			return resolved
		}
		return exe
	}
	return "sentra"
}

func (m *Manager) configureFishPath(binDir string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	confDir := filepath.Join(homeDir, ".config", "fish", "conf.d")
	if mkErr := os.MkdirAll(confDir, 0o755); mkErr != nil {
		return fmt.Errorf("create fish conf.d directory: %w", mkErr)
	}

	fishSnippet := fmt.Sprintf(`# Sentra Managed Runtimes PATH
if test -d %q
    fish_add_path -g %q
end
`, binDir, binDir)

	return os.WriteFile(filepath.Join(confDir, "sentra.fish"), []byte(fishSnippet), 0o644)
}

func (m *Manager) configureBashPath(binDir string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	bashrcPath := filepath.Join(homeDir, ".bashrc")
	existingBytes, _ := os.ReadFile(bashrcPath)
	existing := string(existingBytes)

	block := fmt.Sprintf("%s\nexport PATH=%q\n%s\n", bashBeginMarker, binDir+":$PATH", bashEndMarker)

	if startIdx := strings.Index(existing, bashBeginMarker); startIdx >= 0 {
		if endIdx := strings.Index(existing[startIdx:], bashEndMarker); endIdx >= 0 {
			endPos := startIdx + endIdx + len(bashEndMarker)
			if endPos < len(existing) && existing[endPos] == '\n' {
				endPos++
			}
			updated := existing[:startIdx] + block + existing[endPos:]
			return os.WriteFile(bashrcPath, []byte(updated), 0o644)
		}
	}

	var out strings.Builder
	out.WriteString(existing)
	if len(existing) > 0 && !strings.HasSuffix(existing, "\n") {
		out.WriteByte('\n')
	}
	out.WriteString("\n" + block)
	return os.WriteFile(bashrcPath, []byte(out.String()), 0o644)
}

func writeExecutableFile(targetPath string, content []byte) error {
	tmpPath := targetPath + ".tmp"
	if err := os.WriteFile(tmpPath, content, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", targetPath, err)
	}
	return os.Rename(tmpPath, targetPath)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return (info.Mode() & 0o111) != 0
}

func prependPathEnv(env []string, dir string) []string {
	updated := make([]string, 0, len(env)+1)
	found := false
	for _, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			oldPath := strings.TrimPrefix(entry, "PATH=")
			updated = append(updated, "PATH="+dir+":"+oldPath)
			found = true
		} else {
			updated = append(updated, entry)
		}
	}
	if !found {
		updated = append(updated, "PATH="+dir)
	}
	return updated
}