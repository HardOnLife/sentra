package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

const (
	AppID      = "id.sentra.DevSuite"
	AppName    = "Sentra"
	AppVersion = "1.0.0"
)

// Config holds user-configurable settings persisted in ~/.config/sentra/config.toml.
type Config struct {
	ProjectsDir        string `toml:"projects_dir"`
	TLD                string `toml:"tld"`
	HTTPPort           int    `toml:"http_port"`
	HTTPSPort          int    `toml:"https_port"`
	SMTPPort           int    `toml:"smtp_port"`
	MariaDBPort        int    `toml:"mariadb_port"`
	DefaultPHPChannel  string `toml:"default_php_channel"`
	DefaultNodeChannel string `toml:"default_node_channel"`
	IdleSleepMinutes   int    `toml:"idle_sleep_minutes"`
	DBSleepMinutes     int    `toml:"db_sleep_minutes"`
	AutoSyncHosts      bool   `toml:"auto_sync_hosts"`
	AutoTLS            bool   `toml:"auto_tls"`

	Paths Paths `toml:"-"`
}

// Paths stores resolved XDG directories and runtime file locations.
type Paths struct {
	ConfigDir       string
	ConfigFile      string
	DataDir         string
	DBPath          string
	DownloadsDir    string
	RuntimesDir     string
	PHPRuntimesDir  string
	ComposerDir     string
	NodeRuntimesDir string
	CertsDir        string
	DomainCertsDir  string
	RootCACert      string
	RootCAKey       string
	DBDataDir       string
	MariaDBDataDir  string
	SnapshotsDir    string
	SocketsDir      string
	MariaDBSocket   string
	LogsDir         string
}

// DefaultConfig returns the baseline configuration for a fresh installation.
func DefaultConfig() (*Config, error) {
	paths, err := ResolvePaths()
	if err != nil {
		return nil, err
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve user home directory: %w", err)
	}

	return &Config{
		ProjectsDir:        filepath.Join(homeDir, "WebProjects"),
		TLD:                "test",
		HTTPPort:           8080,
		HTTPSPort:          8443,
		SMTPPort:           1025,
		MariaDBPort:        3306,
		DefaultPHPChannel:  "8.4",
		DefaultNodeChannel: "22",
		IdleSleepMinutes:   10,
		DBSleepMinutes:     30,
		AutoSyncHosts:      true,
		AutoTLS:            true,
		Paths:              paths,
	}, nil
}

// ResolvePaths computes all XDG Base Directory paths used by Sentra.
func ResolvePaths() (Paths, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve user home directory: %w", err)
	}

	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" {
		xdgConfig = filepath.Join(homeDir, ".config")
	}

	xdgData := os.Getenv("XDG_DATA_HOME")
	if xdgData == "" {
		xdgData = filepath.Join(homeDir, ".local", "share")
	}

	configDir := filepath.Join(xdgConfig, "sentra")
	dataDir := filepath.Join(xdgData, "sentra")
	runtimesDir := filepath.Join(dataDir, "runtimes")
	certsDir := filepath.Join(dataDir, "certs")
	dbDataDir := filepath.Join(dataDir, "db-data")
	socketsDir := filepath.Join(dataDir, "sockets")

	return Paths{
		ConfigDir:       configDir,
		ConfigFile:      filepath.Join(configDir, "config.toml"),
		DataDir:         dataDir,
		DBPath:          filepath.Join(dataDir, "sentra.db"),
		DownloadsDir:    filepath.Join(dataDir, "downloads"),
		RuntimesDir:     runtimesDir,
		PHPRuntimesDir:  filepath.Join(runtimesDir, "php"),
		ComposerDir:     filepath.Join(runtimesDir, "composer"),
		NodeRuntimesDir: filepath.Join(runtimesDir, "node"),
		CertsDir:        certsDir,
		DomainCertsDir:  filepath.Join(certsDir, "domains"),
		RootCACert:      filepath.Join(certsDir, "sentra-root-ca.crt"),
		RootCAKey:       filepath.Join(certsDir, "sentra-root-ca.key"),
		DBDataDir:       dbDataDir,
		MariaDBDataDir:  filepath.Join(dbDataDir, "mariadb"),
		SnapshotsDir:    filepath.Join(dataDir, "snapshots"),
		SocketsDir:      socketsDir,
		MariaDBSocket:   filepath.Join(socketsDir, "mariadb.sock"),
		LogsDir:         filepath.Join(dataDir, "logs"),
	}, nil
}

// Load reads ~/.config/sentra/config.toml or initializes it with defaults if missing.
func Load() (*Config, error) {
	cfg, err := DefaultConfig()
	if err != nil {
		return nil, err
	}

	if err := cfg.EnsureDirectories(); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(cfg.Paths.ConfigFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if saveErr := cfg.Save(); saveErr != nil {
				return nil, fmt.Errorf("write default config: %w", saveErr)
			}
			return cfg, nil
		}
		return nil, fmt.Errorf("read config file: %w", err)
	}

	if _, err := toml.Decode(string(data), cfg); err != nil {
		return nil, fmt.Errorf("parse config.toml: %w", err)
	}

	if err := cfg.EnsureDirectories(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Save writes the current configuration atomically to ~/.config/sentra/config.toml.
func (c *Config) Save() error {
	if err := os.MkdirAll(c.Paths.ConfigDir, 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	var buf bytes.Buffer
	encoder := toml.NewEncoder(&buf)
	if err := encoder.Encode(c); err != nil {
		return fmt.Errorf("encode config to TOML: %w", err)
	}

	tmpFile := c.Paths.ConfigFile + ".tmp"
	if err := os.WriteFile(tmpFile, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write temporary config file: %w", err)
	}

	if err := os.Rename(tmpFile, c.Paths.ConfigFile); err != nil {
		return fmt.Errorf("commit config file: %w", err)
	}

	return nil
}

// EnsureDirectories creates all required XDG user-space directories.
func (c *Config) EnsureDirectories() error {
	dirs := []string{
		c.Paths.ConfigDir,
		c.Paths.DataDir,
		c.Paths.DownloadsDir,
		c.Paths.PHPRuntimesDir,
		c.Paths.ComposerDir,
		c.Paths.NodeRuntimesDir,
		c.Paths.CertsDir,
		c.Paths.DomainCertsDir,
		c.Paths.MariaDBDataDir,
		c.Paths.SnapshotsDir,
		c.Paths.SocketsDir,
		c.Paths.LogsDir,
		c.ProjectsDir,
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}

	return nil
}