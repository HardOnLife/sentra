package proxy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sentra/internal/config"
	"sentra/internal/store"
)

// Scanner discovers web applications in ProjectsDir and detects their framework stacks.
type Scanner struct {
	cfg   *config.Config
	store *store.Store
}

// NewScanner creates a project directory scanner.
func NewScanner(cfg *config.Config, st *store.Store) *Scanner {
	return &Scanner{
		cfg:   cfg,
		store: st,
	}
}

// Scan inspects ProjectsDir, upserts discovered projects, and removes deleted folders from SQLite.
func (sc *Scanner) Scan() ([]store.Project, error) {
	if err := os.MkdirAll(sc.cfg.ProjectsDir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure projects directory: %w", err)
	}

	entries, err := os.ReadDir(sc.cfg.ProjectsDir)
	if err != nil {
		return nil, fmt.Errorf("read projects directory %s: %w", sc.cfg.ProjectsDir, err)
	}

	existingProjects, err := sc.store.ListProjects()
	if err != nil {
		return nil, err
	}

	usedPorts := make(map[int]bool)
	for _, p := range existingProjects {
		if p.TargetPort > 0 {
			usedPorts[p.TargetPort] = true
		}
	}

	discovered := make(map[string]bool)
	nextVitePort := 5173

	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}

		name := entry.Name()
		discovered[name] = true
		projectPath := filepath.Join(sc.cfg.ProjectsDir, name)
		domain := fmt.Sprintf("%s.%s", strings.ToLower(name), sc.cfg.TLD)

		framework, defaultRuntime, dbMode := sc.detectProjectStack(projectPath)
		targetPort := 0

		existing, err := sc.store.GetProjectByName(name)
		if err != nil {
			return nil, err
		}

		if existing != nil {
			targetPort = existing.TargetPort
			if framework == "Node/Vite" && targetPort == 0 {
				targetPort = allocatePort(usedPorts, &nextVitePort)
			}
			if err := sc.store.UpsertProject(store.Project{
				Name:           name,
				Domain:         domain,
				Path:           projectPath,
				Framework:      framework,
				RuntimeChannel: existing.RuntimeChannel,
				DBMode:         existing.DBMode,
				TargetPort:     targetPort,
				HTTPSEnabled:   existing.HTTPSEnabled,
				LiveReload:     existing.LiveReload,
				IsRunning:      existing.IsRunning,
			}); err != nil {
				return nil, err
			}
		} else {
			if framework == "Node/Vite" {
				targetPort = allocatePort(usedPorts, &nextVitePort)
			}
			if err := sc.store.UpsertProject(store.Project{
				Name:           name,
				Domain:         domain,
				Path:           projectPath,
				Framework:      framework,
				RuntimeChannel: defaultRuntime,
				DBMode:         dbMode,
				TargetPort:     targetPort,
				HTTPSEnabled:   true,
				LiveReload:     true,
				IsRunning:      true,
			}); err != nil {
				return nil, err
			}
		}
	}

	for _, existing := range existingProjects {
		if !discovered[existing.Name] {
			_ = sc.store.DeleteProject(existing.Name)
		}
	}

	return sc.store.ListProjects()
}

// CreateStarterProject scaffolds a new local web project directory and registers it.
func (sc *Scanner) CreateStarterProject(rawName, template string) (*store.Project, error) {
	cleanName := sanitizeProjectName(rawName)
	if cleanName == "" {
		return nil, fmt.Errorf("project name must contain letters or numbers")
	}

	projectPath := filepath.Join(sc.cfg.ProjectsDir, cleanName)
	if _, err := os.Stat(projectPath); err == nil {
		return nil, fmt.Errorf("project directory %s already exists", cleanName)
	}

	if err := os.MkdirAll(projectPath, 0o755); err != nil {
		return nil, fmt.Errorf("create project folder: %w", err)
	}

	switch template {
	case "PHP App":
		indexPHP := fmt.Sprintf(`<?php
declare(strict_types=1);
header('Content-Type: text/html; charset=utf-8');
?>
<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="utf-8">
    <title>%s</title>
</head>
<body>
    <h1>%s</h1>
    <p>Running on PHP <?= PHP_VERSION ?> via Sentra.</p>
</body>
</html>
`, cleanName, cleanName)
		if err := os.WriteFile(filepath.Join(projectPath, "index.php"), []byte(indexPHP), 0o644); err != nil {
			return nil, err
		}

	case "Node/Vite":
		pkgJSON := fmt.Sprintf(`{
  "name": "%s",
  "private": true,
  "version": "0.1.0",
  "scripts": {
    "dev": "vite --port 5173"
  }
}
`, cleanName)
		if err := os.WriteFile(filepath.Join(projectPath, "package.json"), []byte(pkgJSON), 0o644); err != nil {
			return nil, err
		}
		indexHTML := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="utf-8">
    <title>%s</title>
</head>
<body>
    <h1>%s</h1>
    <p>Node/Vite workspace managed by Sentra.</p>
</body>
</html>
`, cleanName, cleanName)
		if err := os.WriteFile(filepath.Join(projectPath, "index.html"), []byte(indexHTML), 0o644); err != nil {
			return nil, err
		}

	default:
		indexHTML := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="utf-8">
    <title>%s</title>
</head>
<body>
    <h1>%s</h1>
    <p>Static site served locally by Sentra.</p>
</body>
</html>
`, cleanName, cleanName)
		if err := os.WriteFile(filepath.Join(projectPath, "index.html"), []byte(indexHTML), 0o644); err != nil {
			return nil, err
		}
	}

	if _, err := sc.Scan(); err != nil {
		return nil, err
	}

	return sc.store.GetProjectByName(cleanName)
}

func (sc *Scanner) detectProjectStack(projectPath string) (framework, runtimeChannel, dbMode string) {
	phpDefault := "php-" + sc.cfg.DefaultPHPChannel
	nodeDefault := "node-" + sc.cfg.DefaultNodeChannel

	if fileExists(filepath.Join(projectPath, "artisan")) {
		return "Laravel", phpDefault, detectDBModeFromEnv(projectPath)
	}

	if fileExists(filepath.Join(projectPath, "wp-config.php")) || dirExists(filepath.Join(projectPath, "wp-includes")) {
		return "WordPress", phpDefault, "mariadb"
	}

	if fileExists(filepath.Join(projectPath, "package.json")) &&
		!fileExists(filepath.Join(projectPath, "index.php")) &&
		!fileExists(filepath.Join(projectPath, "public", "index.php")) {
		return "Node/Vite", nodeDefault, "sqlite"
	}

	if fileExists(filepath.Join(projectPath, "index.php")) ||
		fileExists(filepath.Join(projectPath, "public", "index.php")) ||
		hasPHPFiles(projectPath) {
		return "PHP App", phpDefault, "sqlite"
	}

	return "Static HTML", "static", "sqlite"
}

func detectDBModeFromEnv(projectPath string) string {
	envBytes, err := os.ReadFile(filepath.Join(projectPath, ".env"))
	if err != nil {
		return "sqlite"
	}
	for _, line := range strings.Split(string(envBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "DB_CONNECTION=") {
			val := strings.Trim(strings.TrimPrefix(trimmed, "DB_CONNECTION="), `"'`)
			if val == "mysql" || val == "mariadb" {
				return "mariadb"
			}
		}
	}
	return "sqlite"
}

func allocatePort(used map[int]bool, cursor *int) int {
	for used[*cursor] {
		*cursor++
	}
	port := *cursor
	used[port] = true
	*cursor++
	return port
}

func sanitizeProjectName(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func hasPHPFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".php") {
			return true
		}
	}
	return false
}