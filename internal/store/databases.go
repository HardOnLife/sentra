package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// DBService tracks the state of the isolated user-space MariaDB daemon.
type DBService struct {
	ID            int64
	Name          string
	Engine        string
	Port          int
	SocketPath    string
	IsInitialized bool
	IsRunning     bool
	PID           int
	MemoryMB      int
}

// DBSnapshot represents a compressed Database Time-Machine archive.
type DBSnapshot struct {
	ID          int64
	ProjectName string
	DBEngine    string
	DBName      string
	TargetPath  string
	Filename    string
	SizeLabel   string
	CreatedAt   string
}

// GetDBService retrieves the state of the named database service (e.g. "MariaDB").
func (s *Store) GetDBService(name string) (*DBService, error) {
	row := s.db.QueryRow(`
		SELECT id, name, engine, port, socket_path,
		       is_initialized, is_running, pid, memory_mb
		FROM db_services
		WHERE name = ?
	`, name)

	var svc DBService
	var isInit, isRunning int
	err := row.Scan(
		&svc.ID, &svc.Name, &svc.Engine, &svc.Port, &svc.SocketPath,
		&isInit, &isRunning, &svc.PID, &svc.MemoryMB,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get db service %s: %w", name, err)
	}

	svc.IsInitialized = isInit == 1
	svc.IsRunning = isRunning == 1
	return &svc, nil
}

// UpdateDBServiceState persists initialization, PID, and memory metrics for MariaDB.
func (s *Store) UpdateDBServiceState(name string, initialized, running bool, pid, memoryMB int) error {
	_, err := s.db.Exec(`
		UPDATE db_services
		SET is_initialized = ?, is_running = ?, pid = ?, memory_mb = ?
		WHERE name = ?
	`, boolToInt(initialized), boolToInt(running), pid, memoryMB, name)
	if err != nil {
		return fmt.Errorf("update db service %s: %w", name, err)
	}
	return nil
}

// ListSnapshots returns all saved Database Time-Machine snapshots newest first.
func (s *Store) ListSnapshots() ([]DBSnapshot, error) {
	rows, err := s.db.Query(`
		SELECT id, project_name, db_engine, db_name, target_path,
		       filename, size_label, created_at
		FROM db_snapshots
		ORDER BY id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("query db snapshots: %w", err)
	}
	defer rows.Close()

	var list []DBSnapshot
	for rows.Next() {
		var snap DBSnapshot
		err := rows.Scan(
			&snap.ID, &snap.ProjectName, &snap.DBEngine, &snap.DBName,
			&snap.TargetPath, &snap.Filename, &snap.SizeLabel, &snap.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan db snapshot: %w", err)
		}
		list = append(list, snap)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate db snapshots: %w", err)
	}

	return list, nil
}

// CreateSnapshot inserts a new Database Time-Machine metadata record.
func (s *Store) CreateSnapshot(snap DBSnapshot) (int64, error) {
	res, err := s.db.Exec(`
		INSERT INTO db_snapshots (
			project_name, db_engine, db_name, target_path,
			filename, size_label, created_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`,
		snap.ProjectName, snap.DBEngine, snap.DBName, snap.TargetPath,
		snap.Filename, snap.SizeLabel, snap.CreatedAt,
	)
	if err != nil {
		return 0, fmt.Errorf("insert db snapshot: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("retrieve snapshot id: %w", err)
	}
	return id, nil
}

// DeleteSnapshot removes a snapshot metadata entry by ID.
func (s *Store) DeleteSnapshot(id int64) error {
	_, err := s.db.Exec(`DELETE FROM db_snapshots WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete db snapshot %d: %w", id, err)
	}
	return nil
}