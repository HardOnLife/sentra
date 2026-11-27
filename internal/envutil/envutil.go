package envutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WireOptions describes target local service parameters for a project's .env file.
type WireOptions struct {
	ProjectName string
	ProjectPath string
	Domain      string
	HTTPSPort   int
	DBEngine    string // "sqlite" or "mariadb"
	DBName      string
	MariaDBPort int
	ValkeyPort  int
	SMTPPort    int
}

// WireProjectEnv updates or creates <ProjectPath>/.env with local HTTPS, database, Valkey/Redis, and SMTP settings.
func WireProjectEnv(opts WireOptions) (string, error) {
	if strings.TrimSpace(opts.ProjectPath) == "" {
		return "", fmt.Errorf("project path is required")
	}

	envPath := filepath.Join(opts.ProjectPath, ".env")
	examplePath := filepath.Join(opts.ProjectPath, ".env.example")

	rawContent := ""
	if data, err := os.ReadFile(envPath); err == nil {
		rawContent = string(data)
	} else if exData, exErr := os.ReadFile(examplePath); exErr == nil {
		rawContent = string(exData)
	}

	appURL := fmt.Sprintf("https://%s:%d", opts.Domain, opts.HTTPSPort)
	if opts.HTTPSPort == 443 {
		appURL = fmt.Sprintf("https://%s", opts.Domain)
	}

	valkeyPort := opts.ValkeyPort
	if valkeyPort <= 0 {
		valkeyPort = 6379
	}

	updates := map[string]string{
		"APP_URL":         appURL,
		"REDIS_CLIENT":    "phpredis",
		"REDIS_HOST":      "127.0.0.1",
		"REDIS_PORT":      fmt.Sprintf("%d", valkeyPort),
		"REDIS_PASSWORD":  "null",
		"MAIL_MAILER":     "smtp",
		"MAIL_HOST":       "127.0.0.1",
		"MAIL_PORT":       fmt.Sprintf("%d", opts.SMTPPort),
		"MAIL_USERNAME":   "null",
		"MAIL_PASSWORD":   "null",
		"MAIL_ENCRYPTION": "null",
	}

	orderedKeys := []string{
		"APP_URL",
		"DB_CONNECTION",
		"DB_HOST",
		"DB_PORT",
		"DB_DATABASE",
		"DB_USERNAME",
		"DB_PASSWORD",
		"REDIS_CLIENT",
		"REDIS_HOST",
		"REDIS_PORT",
		"REDIS_PASSWORD",
		"MAIL_MAILER",
		"MAIL_HOST",
		"MAIL_PORT",
		"MAIL_USERNAME",
		"MAIL_PASSWORD",
		"MAIL_ENCRYPTION",
	}

	engine := strings.ToLower(strings.TrimSpace(opts.DBEngine))
	if engine == "mariadb" {
		dbName := strings.TrimSpace(opts.DBName)
		if dbName == "" {
			dbName = sanitizeDBIdentifier(opts.ProjectName)
		}
		updates["DB_CONNECTION"] = "mysql"
		updates["DB_HOST"] = "127.0.0.1"
		updates["DB_PORT"] = fmt.Sprintf("%d", opts.MariaDBPort)
		updates["DB_DATABASE"] = dbName
		updates["DB_USERNAME"] = "root"
		updates["DB_PASSWORD"] = ""
	} else {
		sqlitePath := filepath.Join(opts.ProjectPath, "database", "database.sqlite")
		if strings.TrimSpace(opts.DBName) != "" {
			if filepath.IsAbs(opts.DBName) {
				sqlitePath = opts.DBName
			} else {
				sqlitePath = filepath.Join(opts.ProjectPath, "database", filepath.Base(opts.DBName))
			}
		}
		_ = os.MkdirAll(filepath.Dir(sqlitePath), 0o755)

		updates["DB_CONNECTION"] = "sqlite"
		updates["DB_DATABASE"] = sqlitePath
	}

	lines := strings.Split(rawContent, "\n")
	applied := make(map[string]bool)
	var outLines []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			outLines = append(outLines, line)
			continue
		}

		eqIdx := strings.IndexByte(line, '=')
		if eqIdx <= 0 {
			outLines = append(outLines, line)
			continue
		}

		key := strings.TrimSpace(line[:eqIdx])
		if newVal, exists := updates[key]; exists {
			outLines = append(outLines, fmt.Sprintf("%s=%s", key, formatEnvValue(newVal)))
			applied[key] = true
		} else {
			outLines = append(outLines, line)
		}
	}

	var missing []string
	for _, k := range orderedKeys {
		val, exists := updates[k]
		if !exists || applied[k] {
			continue
		}
		missing = append(missing, fmt.Sprintf("%s=%s", k, formatEnvValue(val)))
	}

	if len(missing) > 0 {
		if len(outLines) > 0 && strings.TrimSpace(outLines[len(outLines)-1]) != "" {
			outLines = append(outLines, "")
		}
		outLines = append(outLines, "# Managed by Sentra")
		outLines = append(outLines, missing...)
	}

	finalBody := strings.TrimRight(strings.Join(outLines, "\n"), "\n") + "\n"
	tmpPath := envPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(finalBody), 0o644); err != nil {
		return "", fmt.Errorf("write temporary .env: %w", err)
	}
	if err := os.Rename(tmpPath, envPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("replace .env: %w", err)
	}

	return envPath, nil
}

func formatEnvValue(val string) string {
	if strings.ContainsAny(val, " \t#") {
		return `"` + strings.ReplaceAll(val, `"`, `\"`) + `"`
	}
	return val
}

func sanitizeDBIdentifier(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return "app_db"
	}
	return res
}