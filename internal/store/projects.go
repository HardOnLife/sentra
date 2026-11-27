package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Project represents a local web application managed by Sentra.
type Project struct {
	ID             int64
	Name           string
	Domain         string
	Path           string
	Framework      string
	RuntimeChannel string
	DBMode         string
	TargetPort     int
	HTTPSEnabled   bool
	LiveReload     bool
	IsRunning      bool
}

// ListProjects returns all registered projects sorted alphabetically by name.
func (s *Store) ListProjects() ([]Project, error) {
	rows, err := s.db.Query(`
		SELECT id, name, domain, path, framework, runtime_channel,
		       db_mode, target_port, https_enabled, live_reload, is_running
		FROM projects
		ORDER BY name ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query projects: %w", err)
	}
	defer rows.Close()

	var projects []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project rows: %w", err)
	}

	return projects, nil
}

// GetProjectByName fetches a single project by its folder name.
func (s *Store) GetProjectByName(name string) (*Project, error) {
	row := s.db.QueryRow(`
		SELECT id, name, domain, path, framework, runtime_channel,
		       db_mode, target_port, https_enabled, live_reload, is_running
		FROM projects
		WHERE name = ?
	`, name)

	var p Project
	var httpsEnabled, liveReload, isRunning int
	err := row.Scan(
		&p.ID, &p.Name, &p.Domain, &p.Path, &p.Framework, &p.RuntimeChannel,
		&p.DBMode, &p.TargetPort, &httpsEnabled, &liveReload, &isRunning,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get project %s: %w", name, err)
	}

	p.HTTPSEnabled = httpsEnabled == 1
	p.LiveReload = liveReload == 1
	p.IsRunning = isRunning == 1
	return &p, nil
}

// UpsertProject inserts a new project or updates its path, domain, and framework metadata.
func (s *Store) UpsertProject(p Project) error {
	if p.DBMode == "" {
		p.DBMode = "sqlite"
	}

	_, err := s.db.Exec(`
		INSERT INTO projects (
			name, domain, path, framework, runtime_channel,
			db_mode, target_port, https_enabled, live_reload, is_running
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			domain = excluded.domain,
			path = excluded.path,
			framework = excluded.framework
	`,
		p.Name, p.Domain, p.Path, p.Framework, p.RuntimeChannel,
		p.DBMode, p.TargetPort, boolToInt(p.HTTPSEnabled),
		boolToInt(p.LiveReload), boolToInt(p.IsRunning),
	)
	if err != nil {
		return fmt.Errorf("upsert project %s: %w", p.Name, err)
	}
	return nil
}

// UpdateProjectRuntime changes the pinned runtime channel for a project.
func (s *Store) UpdateProjectRuntime(name, runtimeChannel string) error {
	_, err := s.db.Exec(`
		UPDATE projects SET runtime_channel = ? WHERE name = ?
	`, runtimeChannel, name)
	if err != nil {
		return fmt.Errorf("update runtime for project %s: %w", name, err)
	}
	return nil
}

// UpdateProjectDBMode switches a project between 'sqlite' and 'mariadb'.
func (s *Store) UpdateProjectDBMode(name, dbMode string) error {
	_, err := s.db.Exec(`
		UPDATE projects SET db_mode = ? WHERE name = ?
	`, dbMode, name)
	if err != nil {
		return fmt.Errorf("update db mode for project %s: %w", name, err)
	}
	return nil
}

// UpdateProjectFlags updates HTTPS, Live-Reload, and active routing toggles.
func (s *Store) UpdateProjectFlags(name string, httpsEnabled, liveReload, isRunning bool) error {
	_, err := s.db.Exec(`
		UPDATE projects
		SET https_enabled = ?, live_reload = ?, is_running = ?
		WHERE name = ?
	`, boolToInt(httpsEnabled), boolToInt(liveReload), boolToInt(isRunning), name)
	if err != nil {
		return fmt.Errorf("update flags for project %s: %w", name, err)
	}
	return nil
}

// DeleteProject removes a project entry from Sentra's state database.
func (s *Store) DeleteProject(name string) error {
	_, err := s.db.Exec(`DELETE FROM projects WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("delete project %s: %w", name, err)
	}
	return nil
}

func scanProject(rows *sql.Rows) (Project, error) {
	var p Project
	var httpsEnabled, liveReload, isRunning int
	err := rows.Scan(
		&p.ID, &p.Name, &p.Domain, &p.Path, &p.Framework, &p.RuntimeChannel,
		&p.DBMode, &p.TargetPort, &httpsEnabled, &liveReload, &isRunning,
	)
	if err != nil {
		return Project{}, fmt.Errorf("scan project row: %w", err)
	}
	p.HTTPSEnabled = httpsEnabled == 1
	p.LiveReload = liveReload == 1
	p.IsRunning = isRunning == 1
	return p, nil
}