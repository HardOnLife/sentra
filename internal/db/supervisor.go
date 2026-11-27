package db

import (
	"bufio"
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"sentra/internal/config"
	"sentra/internal/store"

	_ "modernc.org/sqlite"
)

var validDBNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// SQLiteDBInfo describes a discovered project-local SQLite database file.
type SQLiteDBInfo struct {
	ProjectName string
	DBName      string
	Path        string
	SizeLabel   string
}

// Supervisor manages zero-config project SQLite files and the isolated user-space MariaDB daemon.
type Supervisor struct {
	cfg   *config.Config
	store *store.Store

	mu      sync.Mutex
	cmd     *exec.Cmd
	pidPath string
	logPath string
}

// NewSupervisor creates a database lifecycle supervisor.
func NewSupervisor(cfg *config.Config, st *store.Store) *Supervisor {
	return &Supervisor{
		cfg:     cfg,
		store:   st,
		pidPath: filepath.Join(cfg.Paths.SocketsDir, "mariadb.pid"),
		logPath: filepath.Join(cfg.Paths.LogsDir, "mariadb.log"),
	}
}

// DiscoverSQLiteDatabases scans registered projects for .sqlite, .sqlite3, and .db files.
func (s *Supervisor) DiscoverSQLiteDatabases() ([]SQLiteDBInfo, error) {
	projects, err := s.store.ListProjects()
	if err != nil {
		return nil, err
	}

	var results []SQLiteDBInfo
	seen := make(map[string]bool)

	for _, proj := range projects {
		searchDirs := []string{
			filepath.Join(proj.Path, "database"),
			proj.Path,
		}

		for _, dir := range searchDirs {
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(entry.Name()))
				if ext != ".sqlite" && ext != ".sqlite3" && ext != ".db" {
					continue
				}

				fullPath := filepath.Join(dir, entry.Name())
				if seen[fullPath] {
					continue
				}
				seen[fullPath] = true

				sizeLabel := "0 KB"
				if info, statErr := entry.Info(); statErr == nil {
					sizeLabel = formatByteSize(info.Size())
				}

				results = append(results, SQLiteDBInfo{
					ProjectName: proj.Name,
					DBName:      entry.Name(),
					Path:        fullPath,
					SizeLabel:   sizeLabel,
				})
			}
		}
	}

	return results, nil
}

// CreateProjectSQLiteDB creates and initializes a SQLite database inside <project>/database/.
func (s *Supervisor) CreateProjectSQLiteDB(projectName, rawFilename string) (string, error) {
	proj, err := s.store.GetProjectByName(projectName)
	if err != nil {
		return "", err
	}
	if proj == nil {
		return "", fmt.Errorf("project %s not found", projectName)
	}

	filename := strings.TrimSpace(rawFilename)
	if filename == "" {
		filename = "database.sqlite"
	}
	filename = filepath.Base(filename)
	ext := strings.ToLower(filepath.Ext(filename))
	if ext != ".sqlite" && ext != ".sqlite3" && ext != ".db" {
		filename += ".sqlite"
	}

	dbDir := filepath.Join(proj.Path, "database")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return "", fmt.Errorf("create project database directory: %w", err)
	}

	targetPath := filepath.Join(dbDir, filename)
	db, err := sql.Open("sqlite", targetPath)
	if err != nil {
		return "", fmt.Errorf("initialize SQLite file: %w", err)
	}
	if _, execErr := db.Exec("PRAGMA journal_mode=WAL;"); execErr != nil {
		_ = db.Close()
		return "", fmt.Errorf("configure SQLite WAL mode: %w", execErr)
	}
	if closeErr := db.Close(); closeErr != nil {
		return "", fmt.Errorf("close initialized SQLite file: %w", closeErr)
	}

	_ = s.store.UpdateProjectDBMode(proj.Name, "sqlite")
	return targetPath, nil
}

// EnsureInitialized initializes ~/.local/share/sentra/db-data/mariadb via mariadb-install-db on first use.
func (s *Supervisor) EnsureInitialized() error {
	if err := os.MkdirAll(s.cfg.Paths.MariaDBDataDir, 0o755); err != nil {
		return fmt.Errorf("create MariaDB data directory: %w", err)
	}

	mysqlSystemDir := filepath.Join(s.cfg.Paths.MariaDBDataDir, "mysql")
	if info, err := os.Stat(mysqlSystemDir); err == nil && info.IsDir() {
		return nil
	}

	installBin, err := findFirstBinary("mariadb-install-db", "mysql_install_db")
	if err != nil {
		return fmt.Errorf("mariadb-install-db not found (install mariadb-server package): %w", err)
	}

	cmd := exec.Command(
		installBin,
		"--no-defaults",
		"--datadir="+s.cfg.Paths.MariaDBDataDir,
		"--auth-root-authentication-method=normal",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if runErr := cmd.Run(); runErr != nil {
		detail := strings.TrimSpace(out.String())
		if detail != "" {
			return fmt.Errorf("mariadb-install-db failed (%s): %w", detail, runErr)
		}
		return fmt.Errorf("mariadb-install-db failed: %w", runErr)
	}

	return s.store.UpdateDBServiceState("MariaDB", true, false, 0, 0)
}

// StartMariaDB initializes (if needed) and launches the isolated user-space mariadbd daemon.
func (s *Supervisor) StartMariaDB() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	svc, err := s.store.GetDBService("MariaDB")
	if err != nil {
		return err
	}
	if svc != nil && svc.IsRunning && svc.PID > 0 && isProcessAlive(svc.PID) {
		return nil
	}

	if err := s.EnsureInitialized(); err != nil {
		return err
	}

	daemonBin, err := findFirstBinary("mariadbd", "mysqld")
	if err != nil {
		return fmt.Errorf("mariadbd binary not found (install mariadb-server package): %w", err)
	}

	_ = os.Remove(s.cfg.Paths.MariaDBSocket)
	_ = os.Remove(s.pidPath)

	args := []string{
		"--no-defaults",
		"--datadir=" + s.cfg.Paths.MariaDBDataDir,
		"--socket=" + s.cfg.Paths.MariaDBSocket,
		"--pid-file=" + s.pidPath,
		"--log-error=" + s.logPath,
		"--bind-address=127.0.0.1",
		fmt.Sprintf("--port=%d", s.cfg.MariaDBPort),
		"--skip-networking=0",
	}

	cmd := exec.Command(daemonBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start mariadbd: %w", err)
	}

	pid := cmd.Process.Pid
	s.cmd = cmd

	go func(c *exec.Cmd) {
		_ = c.Wait()
		s.mu.Lock()
		if s.cmd == c {
			s.cmd = nil
		}
		s.mu.Unlock()
		_ = s.store.UpdateDBServiceState("MariaDB", true, false, 0, 0)
	}(cmd)

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(s.cfg.Paths.MariaDBSocket); statErr == nil {
			break
		}
		if !isProcessAlive(pid) {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}

	if _, statErr := os.Stat(s.cfg.Paths.MariaDBSocket); statErr != nil {
		if isProcessAlive(pid) {
			_ = cmd.Process.Kill()
		}
		return fmt.Errorf("MariaDB failed to bind socket %s (check %s)", s.cfg.Paths.MariaDBSocket, s.logPath)
	}

	memMB := readProcessRSSMB(pid)
	return s.store.UpdateDBServiceState("MariaDB", true, true, pid, memMB)
}

// StopMariaDB gracefully shuts down the isolated MariaDB daemon.
func (s *Supervisor) StopMariaDB() error {
	s.mu.Lock()
	cmd := s.cmd
	s.cmd = nil
	s.mu.Unlock()

	svc, _ := s.store.GetDBService("MariaDB")
	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	} else if svc != nil && svc.PID > 0 {
		pid = svc.PID
	}

	if pid > 0 && isProcessAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if !isProcessAlive(pid) {
				break
			}
			time.Sleep(80 * time.Millisecond)
		}
		if isProcessAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Release()
	}

	_ = os.Remove(s.cfg.Paths.MariaDBSocket)
	_ = os.Remove(s.pidPath)

	initialized := svc != nil && svc.IsInitialized
	if info, err := os.Stat(filepath.Join(s.cfg.Paths.MariaDBDataDir, "mysql")); err == nil && info.IsDir() {
		initialized = true
	}

	return s.store.UpdateDBServiceState("MariaDB", initialized, false, 0, 0)
}

// ReconcileMariaDB synchronizes SQLite service status with actual filesystem and process state.
func (s *Supervisor) ReconcileMariaDB() {
	svc, err := s.store.GetDBService("MariaDB")
	if err != nil || svc == nil {
		return
	}

	initialized := svc.IsInitialized
	if info, statErr := os.Stat(filepath.Join(s.cfg.Paths.MariaDBDataDir, "mysql")); statErr == nil && info.IsDir() {
		initialized = true
	}

	if svc.IsRunning && svc.PID > 0 && isProcessAlive(svc.PID) {
		memMB := readProcessRSSMB(svc.PID)
		_ = s.store.UpdateDBServiceState("MariaDB", initialized, true, svc.PID, memMB)
		return
	}

	_ = s.store.UpdateDBServiceState("MariaDB", initialized, false, 0, 0)
}

// ListMariaDBDatabases queries user databases from the running isolated MariaDB instance.
func (s *Supervisor) ListMariaDBDatabases() ([]string, error) {
	svc, err := s.store.GetDBService("MariaDB")
	if err != nil {
		return nil, err
	}
	if svc == nil || !svc.IsRunning {
		return nil, nil
	}

	clientBin, err := findFirstBinary("mariadb", "mysql")
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(
		clientBin,
		"--no-defaults",
		"--socket="+s.cfg.Paths.MariaDBSocket,
		"-u", "root",
		"-N",
		"-e", "SHOW DATABASES;",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if runErr := cmd.Run(); runErr != nil {
		return nil, fmt.Errorf("query MariaDB databases (%s): %w", strings.TrimSpace(stderr.String()), runErr)
	}

	systemSchemas := map[string]bool{
		"information_schema": true,
		"performance_schema": true,
		"mysql":              true,
		"sys":                true,
	}

	var dbs []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || systemSchemas[strings.ToLower(name)] {
			continue
		}
		dbs = append(dbs, name)
	}
	return dbs, nil
}

// CreateMariaDBDatabase creates a UTF8MB4 database in the isolated MariaDB instance.
func (s *Supervisor) CreateMariaDBDatabase(rawName string) error {
	dbName := strings.TrimSpace(rawName)
	if !validDBNamePattern.MatchString(dbName) {
		return fmt.Errorf("database name must contain only letters, numbers, and underscores")
	}

	if err := s.StartMariaDB(); err != nil {
		return err
	}

	clientBin, err := findFirstBinary("mariadb", "mysql")
	if err != nil {
		return err
	}

	sqlStmt := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;", dbName)
	cmd := exec.Command(
		clientBin,
		"--no-defaults",
		"--socket="+s.cfg.Paths.MariaDBSocket,
		"-u", "root",
		"-e", sqlStmt,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if runErr := cmd.Run(); runErr != nil {
		return fmt.Errorf("create MariaDB database %s (%s): %w", dbName, strings.TrimSpace(stderr.String()), runErr)
	}
	return nil
}

func findFirstBinary(names ...string) (string, error) {
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("none of %v found in PATH", names)
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func readProcessRSSMB(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, convErr := strconv.Atoi(fields[1]); convErr == nil {
					mb := kb / 1024
					if mb == 0 && kb > 0 {
						return 1
					}
					return mb
				}
			}
		}
	}
	return 0
}

func formatByteSize(bytesCount int64) string {
	if bytesCount < 1024 {
		return fmt.Sprintf("%d B", bytesCount)
	}
	kb := float64(bytesCount) / 1024.0
	if kb < 1024.0 {
		return fmt.Sprintf("%.1f KB", kb)
	}
	mb := kb / 1024.0
	return fmt.Sprintf("%.2f MB", mb)
}