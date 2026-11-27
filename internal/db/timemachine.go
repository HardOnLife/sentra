package db

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"sentra/internal/config"
	"sentra/internal/store"

	_ "modernc.org/sqlite"
)

// TimeMachine exports compressed .sql.zst snapshots and performs atomic point-in-time restores.
type TimeMachine struct {
	cfg        *config.Config
	store      *store.Store
	supervisor *Supervisor
}

// NewTimeMachine creates a Database Time-Machine manager.
func NewTimeMachine(cfg *config.Config, st *store.Store, sup *Supervisor) *TimeMachine {
	return &TimeMachine{
		cfg:        cfg,
		store:      st,
		supervisor: sup,
	}
}

// CreateSQLiteSnapshot dumps a project SQLite database to logical SQL, compresses it, and records metadata.
func (tm *TimeMachine) CreateSQLiteSnapshot(projectName, sqlitePath string) (*store.DBSnapshot, error) {
	if _, err := os.Stat(sqlitePath); err != nil {
		return nil, fmt.Errorf("SQLite database not found at %s: %w", sqlitePath, err)
	}

	if err := os.MkdirAll(tm.cfg.Paths.SnapshotsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create snapshots directory: %w", err)
	}

	sqlDump, err := dumpSQLiteToSQL(sqlitePath)
	if err != nil {
		return nil, err
	}

	dbName := filepath.Base(sqlitePath)
	stem := sanitizeToken(projectName + "_" + strings.TrimSuffix(dbName, filepath.Ext(dbName)))
	timestamp := time.Now().Format("20060102-150405")
	filename := fmt.Sprintf("%s_%s.sql.zst", stem, timestamp)
	destPath := filepath.Join(tm.cfg.Paths.SnapshotsDir, filename)

	if err := writeCompressedStream(bytes.NewReader(sqlDump), destPath); err != nil {
		return nil, err
	}

	sizeLabel := "0 KB"
	if info, statErr := os.Stat(destPath); statErr == nil {
		sizeLabel = formatByteSize(info.Size())
	}

	snap := store.DBSnapshot{
		ProjectName: projectName,
		DBEngine:    "sqlite",
		DBName:      dbName,
		TargetPath:  sqlitePath,
		Filename:    filename,
		SizeLabel:   sizeLabel,
		CreatedAt:   time.Now().Format("2006-01-02 15:04:05"),
	}

	id, err := tm.store.CreateSnapshot(snap)
	if err != nil {
		_ = os.Remove(destPath)
		return nil, err
	}
	snap.ID = id
	return &snap, nil
}

// CreateMariaDBSnapshot dumps a MariaDB database via mariadb-dump, compresses it with zstd, and records metadata.
func (tm *TimeMachine) CreateMariaDBSnapshot(projectName, dbName string) (*store.DBSnapshot, error) {
	cleanDB := strings.TrimSpace(dbName)
	if !validDBNamePattern.MatchString(cleanDB) {
		return nil, fmt.Errorf("invalid MariaDB database name: %s", dbName)
	}

	if tm.supervisor != nil {
		if err := tm.supervisor.StartMariaDB(); err != nil {
			return nil, err
		}
	}

	dumpBin, err := findFirstBinary("mariadb-dump", "mysqldump")
	if err != nil {
		return nil, fmt.Errorf("mariadb-dump not found: %w", err)
	}

	if err := os.MkdirAll(tm.cfg.Paths.SnapshotsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create snapshots directory: %w", err)
	}

	labelProject := strings.TrimSpace(projectName)
	if labelProject == "" {
		labelProject = cleanDB
	}

	stem := sanitizeToken(labelProject + "_" + cleanDB)
	timestamp := time.Now().Format("20060102-150405")
	filename := fmt.Sprintf("%s_%s.sql.zst", stem, timestamp)
	destPath := filepath.Join(tm.cfg.Paths.SnapshotsDir, filename)

	cmd := exec.Command(
		dumpBin,
		"--no-defaults",
		"--socket="+tm.cfg.Paths.MariaDBSocket,
		"-u", "root",
		"--single-transaction",
		"--routines",
		"--triggers",
		cleanDB,
	)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open mariadb-dump stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mariadb-dump: %w", err)
	}

	compErr := writeCompressedStream(stdout, destPath)
	waitErr := cmd.Wait()

	if compErr != nil {
		_ = os.Remove(destPath)
		return nil, compErr
	}
	if waitErr != nil {
		_ = os.Remove(destPath)
		return nil, fmt.Errorf("mariadb-dump failed (%s): %w", strings.TrimSpace(stderr.String()), waitErr)
	}

	sizeLabel := "0 KB"
	if info, statErr := os.Stat(destPath); statErr == nil {
		sizeLabel = formatByteSize(info.Size())
	}

	snap := store.DBSnapshot{
		ProjectName: labelProject,
		DBEngine:    "mariadb",
		DBName:      cleanDB,
		TargetPath:  "",
		Filename:    filename,
		SizeLabel:   sizeLabel,
		CreatedAt:   time.Now().Format("2006-01-02 15:04:05"),
	}

	id, err := tm.store.CreateSnapshot(snap)
	if err != nil {
		_ = os.Remove(destPath)
		return nil, err
	}
	snap.ID = id
	return &snap, nil
}

// RestoreSnapshot decompresses a snapshot archive and restores it atomically to the target database.
func (tm *TimeMachine) RestoreSnapshot(snapshotID int64) error {
	snapshots, err := tm.store.ListSnapshots()
	if err != nil {
		return err
	}

	var target *store.DBSnapshot
	for i := range snapshots {
		if snapshots[i].ID == snapshotID {
			target = &snapshots[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("snapshot %d not found", snapshotID)
	}

	archivePath := filepath.Join(tm.cfg.Paths.SnapshotsDir, target.Filename)
	sqlBytes, err := readCompressedArchive(archivePath)
	if err != nil {
		return err
	}

	switch target.DBEngine {
	case "sqlite":
		return tm.restoreSQLiteAtomic(target.TargetPath, sqlBytes)
	case "mariadb":
		return tm.restoreMariaDB(target.DBName, sqlBytes)
	default:
		return fmt.Errorf("unsupported snapshot engine: %s", target.DBEngine)
	}
}

// DeleteSnapshot deletes both the snapshot archive on disk and its metadata record.
func (tm *TimeMachine) DeleteSnapshot(snapshotID int64) error {
	snapshots, err := tm.store.ListSnapshots()
	if err != nil {
		return err
	}
	for _, snap := range snapshots {
		if snap.ID == snapshotID {
			_ = os.Remove(filepath.Join(tm.cfg.Paths.SnapshotsDir, snap.Filename))
			break
		}
	}
	return tm.store.DeleteSnapshot(snapshotID)
}

func (tm *TimeMachine) restoreSQLiteAtomic(targetPath string, sqlScript []byte) error {
	if strings.TrimSpace(targetPath) == "" {
		return fmt.Errorf("snapshot has no target SQLite file path")
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("ensure SQLite parent directory: %w", err)
	}

	tmpDB := fmt.Sprintf("%s.restore-%d.tmp", targetPath, time.Now().UnixNano())
	_ = os.Remove(tmpDB)

	db, err := sql.Open("sqlite", tmpDB)
	if err != nil {
		return fmt.Errorf("open temporary SQLite database: %w", err)
	}

	if _, execErr := db.Exec(string(sqlScript)); execErr != nil {
		_ = db.Close()
		_ = os.Remove(tmpDB)
		return fmt.Errorf("replay SQLite snapshot SQL: %w", execErr)
	}

	_, _ = db.Exec("PRAGMA journal_mode=WAL;")
	if closeErr := db.Close(); closeErr != nil {
		_ = os.Remove(tmpDB)
		return fmt.Errorf("close restored SQLite database: %w", closeErr)
	}

	_ = os.Remove(targetPath + "-wal")
	_ = os.Remove(targetPath + "-shm")

	if err := os.Rename(tmpDB, targetPath); err != nil {
		_ = os.Remove(tmpDB)
		return fmt.Errorf("atomically replace target SQLite database: %w", err)
	}

	return nil
}

func (tm *TimeMachine) restoreMariaDB(dbName string, sqlScript []byte) error {
	cleanDB := strings.TrimSpace(dbName)
	if !validDBNamePattern.MatchString(cleanDB) {
		return fmt.Errorf("invalid MariaDB target database: %s", dbName)
	}

	if tm.supervisor != nil {
		if err := tm.supervisor.CreateMariaDBDatabase(cleanDB); err != nil {
			return err
		}
	}

	clientBin, err := findFirstBinary("mariadb", "mysql")
	if err != nil {
		return err
	}

	cmd := exec.Command(
		clientBin,
		"--no-defaults",
		"--socket="+tm.cfg.Paths.MariaDBSocket,
		"-u", "root",
		cleanDB,
	)
	cmd.Stdin = bytes.NewReader(sqlScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if runErr := cmd.Run(); runErr != nil {
		return fmt.Errorf("restore MariaDB database %s (%s): %w", cleanDB, strings.TrimSpace(stderr.String()), runErr)
	}
	return nil
}

func dumpSQLiteToSQL(sqlitePath string) ([]byte, error) {
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		return nil, fmt.Errorf("open SQLite database for export: %w", err)
	}
	defer db.Close()

	var out bytes.Buffer
	out.WriteString("PRAGMA foreign_keys=OFF;\nBEGIN TRANSACTION;\n")

	rows, err := db.Query(`
		SELECT type, name, sql
		FROM sqlite_master
		WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'
		ORDER BY CASE type WHEN 'table' THEN 1 WHEN 'index' THEN 2 WHEN 'trigger' THEN 3 ELSE 4 END, name ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query sqlite_master: %w", err)
	}

	type schemaObj struct {
		objType string
		name    string
		ddl     string
	}
	var objects []schemaObj
	for rows.Next() {
		var obj schemaObj
		if scanErr := rows.Scan(&obj.objType, &obj.name, &obj.ddl); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		objects = append(objects, obj)
	}
	_ = rows.Close()

	for _, obj := range objects {
		out.WriteString(obj.ddl)
		if !strings.HasSuffix(strings.TrimSpace(obj.ddl), ";") {
			out.WriteByte(';')
		}
		out.WriteByte('\n')

		if obj.objType != "table" {
			continue
		}

		quotedTable := `"` + strings.ReplaceAll(obj.name, `"`, `""`) + `"`
		dataRows, qErr := db.Query("SELECT * FROM " + quotedTable)
		if qErr != nil {
			return nil, fmt.Errorf("dump table %s: %w", obj.name, qErr)
		}

		cols, _ := dataRows.Columns()
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}

		for dataRows.Next() {
			if scanErr := dataRows.Scan(ptrs...); scanErr != nil {
				_ = dataRows.Close()
				return nil, scanErr
			}
			formattedVals := make([]string, len(vals))
			for i, v := range vals {
				formattedVals[i] = formatSQLLiteral(v)
			}
			out.WriteString(fmt.Sprintf("INSERT INTO %s VALUES(%s);\n", quotedTable, strings.Join(formattedVals, ",")))
		}
		_ = dataRows.Close()
	}

	out.WriteString("COMMIT;\n")
	return out.Bytes(), nil
}

func formatSQLLiteral(v interface{}) string {
	switch val := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return fmt.Sprintf("%d", val)
	case float64:
		return fmt.Sprintf("%g", val)
	case bool:
		if val {
			return "1"
		}
		return "0"
	case []byte:
		return fmt.Sprintf("X'%x'", val)
	case string:
		return "'" + strings.ReplaceAll(val, "'", "''") + "'"
	default:
		return "'" + strings.ReplaceAll(fmt.Sprintf("%v", val), "'", "''") + "'"
	}
}

func writeCompressedStream(src io.Reader, destPath string) error {
	tmpPath := destPath + ".tmp"
	_ = os.Remove(tmpPath)

	if zstdBin, err := exec.LookPath("zstd"); err == nil {
		cmd := exec.Command(zstdBin, "-q", "-f", "-o", tmpPath)
		cmd.Stdin = src
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if runErr := cmd.Run(); runErr != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("zstd compression failed (%s): %w", strings.TrimSpace(stderr.String()), runErr)
		}
		return os.Rename(tmpPath, destPath)
	}

	outFile, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create compressed snapshot file: %w", err)
	}
	gzw := gzip.NewWriter(outFile)
	if _, copyErr := io.Copy(gzw, src); copyErr != nil {
		_ = gzw.Close()
		_ = outFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("gzip snapshot stream: %w", copyErr)
	}
	if closeErr := gzw.Close(); closeErr != nil {
		_ = outFile.Close()
		_ = os.Remove(tmpPath)
		return closeErr
	}
	if closeErr := outFile.Close(); closeErr != nil {
		_ = os.Remove(tmpPath)
		return closeErr
	}
	return os.Rename(tmpPath, destPath)
}

func readCompressedArchive(archivePath string) ([]byte, error) {
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("read snapshot archive %s: %w", archivePath, err)
	}

	// Check gzip magic header fallback (0x1f 0x8b).
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gzr, gzErr := gzip.NewReader(bytes.NewReader(raw))
		if gzErr != nil {
			return nil, fmt.Errorf("open gzip snapshot: %w", gzErr)
		}
		defer gzr.Close()
		return io.ReadAll(gzr)
	}

	zstdBin, err := exec.LookPath("zstd")
	if err != nil {
		return nil, fmt.Errorf("zstd binary required to decompress snapshot: %w", err)
	}

	cmd := exec.Command(zstdBin, "-dc")
	cmd.Stdin = bytes.NewReader(raw)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if runErr := cmd.Run(); runErr != nil {
		return nil, fmt.Errorf("zstd decompression failed (%s): %w", strings.TrimSpace(stderr.String()), runErr)
	}

	return stdout.Bytes(), nil
}

func sanitizeToken(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_-")
	if res == "" {
		return "snapshot"
	}
	return res
}