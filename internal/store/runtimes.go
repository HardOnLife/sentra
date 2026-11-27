package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Runtime tracks an isolated web runtime slot (PHP, Composer, or Node.js).
type Runtime struct {
	ID               int64
	Kind             string
	Channel          string
	DisplayName      string
	InstalledVersion string
	LatestVersion    string
	PreviousVersion  string
	Installed        bool
	WorkerRunning    bool
	WorkerPID        int
	SocketPath       string
	BinaryPath       string
	SizeMB           int
}

// ListRuntimes returns all configured runtime slots ordered by kind and channel.
func (s *Store) ListRuntimes() ([]Runtime, error) {
	rows, err := s.db.Query(`
		SELECT id, kind, channel, display_name, installed_version, latest_version,
		       previous_version, installed, worker_running, worker_pid,
		       socket_path, binary_path, size_mb
		FROM runtimes
		ORDER BY kind ASC, channel DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("query runtimes: %w", err)
	}
	defer rows.Close()

	var list []Runtime
	for rows.Next() {
		var rt Runtime
		var installed, workerRunning int
		err := rows.Scan(
			&rt.ID, &rt.Kind, &rt.Channel, &rt.DisplayName, &rt.InstalledVersion,
			&rt.LatestVersion, &rt.PreviousVersion, &installed, &workerRunning,
			&rt.WorkerPID, &rt.SocketPath, &rt.BinaryPath, &rt.SizeMB,
		)
		if err != nil {
			return nil, fmt.Errorf("scan runtime row: %w", err)
		}
		rt.Installed = installed == 1
		rt.WorkerRunning = workerRunning == 1
		list = append(list, rt)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate runtime rows: %w", err)
	}

	return list, nil
}

// GetRuntimeByChannel fetches a single runtime slot by its channel identifier.
func (s *Store) GetRuntimeByChannel(channel string) (*Runtime, error) {
	row := s.db.QueryRow(`
		SELECT id, kind, channel, display_name, installed_version, latest_version,
		       previous_version, installed, worker_running, worker_pid,
		       socket_path, binary_path, size_mb
		FROM runtimes
		WHERE channel = ?
	`, channel)

	var rt Runtime
	var installed, workerRunning int
	err := row.Scan(
		&rt.ID, &rt.Kind, &rt.Channel, &rt.DisplayName, &rt.InstalledVersion,
		&rt.LatestVersion, &rt.PreviousVersion, &installed, &workerRunning,
		&rt.WorkerPID, &rt.SocketPath, &rt.BinaryPath, &rt.SizeMB,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get runtime %s: %w", channel, err)
	}

	rt.Installed = installed == 1
	rt.WorkerRunning = workerRunning == 1
	return &rt, nil
}

// UpdateRuntimeLatestVersion records the newest available upstream release version.
func (s *Store) UpdateRuntimeLatestVersion(channel, latestVersion string) error {
	_, err := s.db.Exec(`
		UPDATE runtimes SET latest_version = ? WHERE channel = ?
	`, latestVersion, channel)
	if err != nil {
		return fmt.Errorf("update latest version for %s: %w", channel, err)
	}
	return nil
}

// UpdateRuntimeInstallState persists installation, rollback, and binary metadata.
func (s *Store) UpdateRuntimeInstallState(
	channel string,
	installed bool,
	installedVersion string,
	previousVersion string,
	binaryPath string,
	sizeMB int,
) error {
	_, err := s.db.Exec(`
		UPDATE runtimes
		SET installed = ?,
		    installed_version = ?,
		    previous_version = ?,
		    binary_path = ?,
		    size_mb = ?
		WHERE channel = ?
	`, boolToInt(installed), installedVersion, previousVersion, binaryPath, sizeMB, channel)
	if err != nil {
		return fmt.Errorf("update install state for %s: %w", channel, err)
	}
	return nil
}

// UpdateRuntimeWorkerState records active PHP-FPM or worker daemon state.
func (s *Store) UpdateRuntimeWorkerState(channel string, running bool, pid int) error {
	_, err := s.db.Exec(`
		UPDATE runtimes
		SET worker_running = ?, worker_pid = ?
		WHERE channel = ?
	`, boolToInt(running), pid, channel)
	if err != nil {
		return fmt.Errorf("update worker state for %s: %w", channel, err)
	}
	return nil
}