package logs

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"sentra/internal/config"
)

// Inspector reads and manages runtime log files inside Sentra's XDG logs directory.
type Inspector struct {
	cfg *config.Config
}

// NewInspector creates a log file reader for PHP-FPM, MariaDB, and Valkey services.
func NewInspector(cfg *config.Config) *Inspector {
	return &Inspector{cfg: cfg}
}

// ReadLog returns the last maxLines lines for the selected service ("php", "mariadb", or "valkey").
func (i *Inspector) ReadLog(channel string, maxLines int) (string, string, error) {
	if maxLines <= 0 {
		maxLines = 200
	}

	targetPath, err := i.resolveLogPath(channel)
	if err != nil {
		return "", "", err
	}

	data, readErr := os.ReadFile(targetPath)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return targetPath, fmt.Sprintf("Log file not created yet (%s).\nStart the service or send a request to generate entries.", targetPath), nil
		}
		return targetPath, "", fmt.Errorf("read %s: %w", targetPath, readErr)
	}

	content := strings.TrimRight(string(data), "\r\n")
	if content == "" {
		return targetPath, "(Log file is currently empty)", nil
	}

	lines := strings.Split(content, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return targetPath, strings.Join(lines, "\n"), nil
}

// ClearLog truncates the selected service log file.
func (i *Inspector) ClearLog(channel string) error {
	targetPath, err := i.resolveLogPath(channel)
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(targetPath); os.IsNotExist(statErr) {
		return nil
	}
	return os.WriteFile(targetPath, []byte(""), 0o644)
}

func (i *Inspector) resolveLogPath(channel string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case "mariadb":
		return filepath.Join(i.cfg.Paths.LogsDir, "mariadb.log"), nil
	case "valkey", "redis":
		return filepath.Join(i.cfg.Paths.LogsDir, "valkey.log"), nil
	case "php", "php-fpm":
		entries, err := os.ReadDir(i.cfg.Paths.LogsDir)
		if err == nil {
			var phpLogs []string
			for _, e := range entries {
				if !e.IsDir() && strings.HasPrefix(e.Name(), "php") && strings.HasSuffix(e.Name(), ".log") {
					phpLogs = append(phpLogs, filepath.Join(i.cfg.Paths.LogsDir, e.Name()))
				}
			}
			if len(phpLogs) > 0 {
				sort.Sort(sort.Reverse(sort.StringSlice(phpLogs)))
				return phpLogs[0], nil
			}
		}
		return filepath.Join(i.cfg.Paths.LogsDir, "php-8.4.log"), nil
	default:
		return "", fmt.Errorf("unknown log channel: %s", channel)
	}
}