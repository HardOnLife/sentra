package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"sentra/internal/config"
	"sentra/internal/store"
)

// SystemToolchain represents a read-only system binary detected via PATH.
type SystemToolchain struct {
	Name string
	Path string
}

// Supervisor manages user-space PHP-FPM pools and UNIX domain sockets.
type Supervisor struct {
	cfg   *config.Config
	store *store.Store

	mu        sync.Mutex
	processes map[string]*exec.Cmd
}

// NewSupervisor creates a runtime process supervisor.
func NewSupervisor(cfg *config.Config, st *store.Store) *Supervisor {
	return &Supervisor{
		cfg:       cfg,
		store:     st,
		processes: make(map[string]*exec.Cmd),
	}
}

// EnsurePHPConfig generates isolated php.ini and php-fpm.conf files for a PHP channel if missing.
func (s *Supervisor) EnsurePHPConfig(channel string) error {
	etcDir := filepath.Join(s.cfg.Paths.PHPRuntimesDir, channel, "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		return fmt.Errorf("create PHP etc directory: %w", err)
	}

	phpIniPath := filepath.Join(etcDir, "php.ini")
	if _, err := os.Stat(phpIniPath); os.IsNotExist(err) {
		iniContent := `; Sentra Isolated PHP Configuration
memory_limit = 256M
upload_max_filesize = 64M
post_max_size = 64M
max_execution_time = 60
display_errors = On
error_reporting = E_ALL
date.timezone = UTC
cgi.fix_pathinfo = 1
`
		if err := os.WriteFile(phpIniPath, []byte(iniContent), 0o644); err != nil {
			return fmt.Errorf("write php.ini: %w", err)
		}
	}

	fpmConfPath := filepath.Join(etcDir, "php-fpm.conf")
	socketPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.sock", channel))
	pidPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.pid", channel))
	logPath := filepath.Join(s.cfg.Paths.LogsDir, fmt.Sprintf("php-%s-fpm.log", channel))

	fpmContent := fmt.Sprintf(`[global]
pid = %s
error_log = %s
daemonize = no

[www]
listen = %s
listen.mode = 0660
pm = ondemand
pm.max_children = 8
pm.process_idle_timeout = 30s
pm.max_requests = 500
clear_env = no
catch_workers_output = yes
`, pidPath, logPath, socketPath)

	if err := os.WriteFile(fpmConfPath, []byte(fpmContent), 0o644); err != nil {
		return fmt.Errorf("write php-fpm.conf: %w", err)
	}

	return nil
}

// StartPHPWorker launches an isolated PHP-FPM pool bound to its UNIX domain socket.
func (s *Supervisor) StartPHPWorker(channel string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rt, err := s.store.GetRuntimeByChannel(channel)
	if err != nil {
		return err
	}
	if rt == nil || !rt.Installed {
		return fmt.Errorf("PHP %s is not installed", channel)
	}

	if rt.WorkerRunning && rt.WorkerPID > 0 && isProcessAlive(rt.WorkerPID) {
		return nil
	}

	if err := s.EnsurePHPConfig(channel); err != nil {
		return err
	}

	channelDir := filepath.Join(s.cfg.Paths.PHPRuntimesDir, channel)
	fpmBin := filepath.Join(channelDir, "current", "bin", "php-fpm")
	if _, err := os.Stat(fpmBin); err != nil {
		return fmt.Errorf("php-fpm binary not found at %s: %w", fpmBin, err)
	}

	socketPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.sock", channel))
	pidPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.pid", channel))
	_ = os.Remove(socketPath)

	fpmConfPath := filepath.Join(channelDir, "etc", "php-fpm.conf")
	phpIniPath := filepath.Join(channelDir, "etc", "php.ini")

	cmd := exec.Command(fpmBin, "--nodaemonize", "--fpm-config", fpmConfPath, "-c", phpIniPath)
	cmd.Dir = channelDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start PHP-FPM %s: %w", channel, err)
	}

	pid := cmd.Process.Pid
	s.processes[channel] = cmd

	go func(ch string, c *exec.Cmd) {
		_ = c.Wait()
		s.mu.Lock()
		delete(s.processes, ch)
		s.mu.Unlock()
		_ = s.store.UpdateRuntimeWorkerState(ch, false, 0)
	}(channel, cmd)

	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(socketPath); statErr == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if _, statErr := os.Stat(socketPath); statErr != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("PHP-FPM %s failed to bind UNIX socket %s (check %s/php-%s-fpm.log)", channel, socketPath, s.cfg.Paths.LogsDir, channel)
	}

	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(pid)), 0o644)
	return s.store.UpdateRuntimeWorkerState(channel, true, pid)
}

// StopPHPWorker gracefully terminates an active PHP-FPM worker pool.
func (s *Supervisor) StopPHPWorker(channel string) error {
	s.mu.Lock()
	cmd, hasManaged := s.processes[channel]
	delete(s.processes, channel)
	s.mu.Unlock()

	rt, _ := s.store.GetRuntimeByChannel(channel)
	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	} else if rt != nil && rt.WorkerPID > 0 {
		pid = rt.WorkerPID
	}

	if pid > 0 && isProcessAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !isProcessAlive(pid) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if isProcessAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}

	if hasManaged && cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Release()
	}

	socketPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.sock", channel))
	pidPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.pid", channel))
	_ = os.Remove(socketPath)
	_ = os.Remove(pidPath)

	return s.store.UpdateRuntimeWorkerState(channel, false, 0)
}

// StopAllWorkers terminates all active PHP-FPM workers cleanly.
func (s *Supervisor) StopAllWorkers() {
	runtimes, err := s.store.ListRuntimes()
	if err != nil {
		return
	}
	for _, rt := range runtimes {
		if rt.Kind == "php" && rt.WorkerRunning {
			_ = s.StopPHPWorker(rt.Channel)
		}
	}
}

// ReconcileWorkers verifies recorded PHP-FPM PIDs against active OS processes.
func (s *Supervisor) ReconcileWorkers() {
	runtimes, err := s.store.ListRuntimes()
	if err != nil {
		return
	}
	for _, rt := range runtimes {
		if rt.Kind != "php" {
			continue
		}
		if rt.WorkerRunning && (rt.WorkerPID <= 0 || !isProcessAlive(rt.WorkerPID)) {
			_ = s.store.UpdateRuntimeWorkerState(rt.Channel, false, 0)
		}
	}
}

// DetectSystemToolchains performs read-only PATH lookups for host developer tools.
func (s *Supervisor) DetectSystemToolchains() []SystemToolchain {
	candidates := []struct {
		label string
		bin   string
	}{
		{label: "Go Compiler", bin: "go"},
		{label: "Python 3", bin: "python3"},
		{label: "MariaDB Server", bin: "mariadbd"},
		{label: "Zstd Compressor", bin: "zstd"},
	}

	var found []SystemToolchain
	for _, c := range candidates {
		if path, err := exec.LookPath(c.bin); err == nil {
			found = append(found, SystemToolchain{
				Name: c.label,
				Path: strings.TrimSpace(path),
			})
		}
	}
	return found
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil
}