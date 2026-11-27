package db

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"sentra/internal/config"
)

const defaultValkeyPort = 6379

// ValkeyStatus holds the runtime state of the isolated Valkey/Redis server.
type ValkeyStatus struct {
	Running  bool
	PID      int
	Port     int
	MemoryMB int
	DataDir  string
}

// ValkeySupervisor manages an isolated user-space Valkey (or Redis) in-memory store.
type ValkeySupervisor struct {
	cfg     *config.Config
	port    int
	dataDir string
	pidPath string
	logPath string

	mu  sync.Mutex
	cmd *exec.Cmd
}

// NewValkeySupervisor constructs an on-demand Valkey/Redis lifecycle supervisor.
func NewValkeySupervisor(cfg *config.Config) *ValkeySupervisor {
	return &ValkeySupervisor{
		cfg:     cfg,
		port:    defaultValkeyPort,
		dataDir: filepath.Join(cfg.Paths.DataDir, "db-data", "valkey"),
		pidPath: filepath.Join(cfg.Paths.SocketsDir, "valkey.pid"),
		logPath: filepath.Join(cfg.Paths.LogsDir, "valkey.log"),
	}
}

// Port returns the local TCP port bound by Valkey (127.0.0.1:6379).
func (v *ValkeySupervisor) Port() int {
	return v.port
}

// DataDir returns the isolated XDG data directory for Valkey persistence.
func (v *ValkeySupervisor) DataDir() string {
	return v.dataDir
}

// Status inspects current process state and resident memory usage.
func (v *ValkeySupervisor) Status() ValkeyStatus {
	v.mu.Lock()
	pid := 0
	if v.cmd != nil && v.cmd.Process != nil {
		pid = v.cmd.Process.Pid
	}
	v.mu.Unlock()

	if pid == 0 {
		pid = v.readPIDFile()
	}

	running := pid > 0 && isProcessAlive(pid)
	memMB := 0
	if running {
		memMB = readProcessRSSMB(pid)
	} else {
		pid = 0
	}

	return ValkeyStatus{
		Running:  running,
		PID:      pid,
		Port:     v.port,
		MemoryMB: memMB,
		DataDir:  v.dataDir,
	}
}

// Reconcile cleans up stale PID files if the Valkey process is no longer alive.
func (v *ValkeySupervisor) Reconcile() {
	pid := v.readPIDFile()
	if pid > 0 && !isProcessAlive(pid) {
		_ = os.Remove(v.pidPath)
	}
}

// Start launches valkey-server (or redis-server fallback) bound strictly to 127.0.0.1.
func (v *ValkeySupervisor) Start() error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if existingPID := v.readPIDFile(); existingPID > 0 && isProcessAlive(existingPID) {
		return nil
	}

	serverBin, err := findFirstBinary("valkey-server", "redis-server")
	if err != nil {
		return fmt.Errorf("valkey-server not found (install via: sudo dnf install valkey): %w", err)
	}

	if mkErr := os.MkdirAll(v.dataDir, 0o755); mkErr != nil {
		return fmt.Errorf("create Valkey data directory: %w", mkErr)
	}
	if mkErr := os.MkdirAll(filepath.Dir(v.pidPath), 0o755); mkErr != nil {
		return fmt.Errorf("create sockets directory: %w", mkErr)
	}
	if mkErr := os.MkdirAll(filepath.Dir(v.logPath), 0o755); mkErr != nil {
		return fmt.Errorf("create logs directory: %w", mkErr)
	}

	_ = os.Remove(v.pidPath)

	args := []string{
		"--bind", "127.0.0.1",
		"--port", strconv.Itoa(v.port),
		"--dir", v.dataDir,
		"--dbfilename", "dump.rdb",
		"--appendonly", "yes",
		"--logfile", v.logPath,
		"--daemonize", "no",
		"--protected-mode", "yes",
	}

	cmd := exec.Command(serverBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if startErr := cmd.Start(); startErr != nil {
		return fmt.Errorf("start Valkey server: %w", startErr)
	}

	pid := cmd.Process.Pid
	v.cmd = cmd
	_ = os.WriteFile(v.pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o644)

	go func(c *exec.Cmd, trackedPID int) {
		_ = c.Wait()
		v.mu.Lock()
		if v.cmd == c {
			v.cmd = nil
		}
		v.mu.Unlock()
		if v.readPIDFile() == trackedPID {
			_ = os.Remove(v.pidPath)
		}
	}(cmd, pid)

	addr := fmt.Sprintf("127.0.0.1:%d", v.port)
	deadline := time.Now().Add(4 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", addr, 150*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		if !isProcessAlive(pid) {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}

	if !ready {
		if isProcessAlive(pid) {
			_ = cmd.Process.Kill()
		}
		_ = os.Remove(v.pidPath)
		return fmt.Errorf("Valkey failed to listen on %s (check %s)", addr, v.logPath)
	}

	return nil
}

// Stop gracefully terminates the isolated Valkey daemon.
func (v *ValkeySupervisor) Stop() error {
	v.mu.Lock()
	cmd := v.cmd
	v.cmd = nil
	v.mu.Unlock()

	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	} else {
		pid = v.readPIDFile()
	}

	if pid > 0 && isProcessAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if !isProcessAlive(pid) {
				break
			}
			time.Sleep(60 * time.Millisecond)
		}
		if isProcessAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Release()
	}

	_ = os.Remove(v.pidPath)
	return nil
}

// FlushAll clears all cached keys from the running local Valkey instance.
func (v *ValkeySupervisor) FlushAll() error {
	cliBin, err := findFirstBinary("valkey-cli", "redis-cli")
	if err != nil {
		return fmt.Errorf("valkey-cli not found: %w", err)
	}

	cmd := exec.Command(cliBin, "-h", "127.0.0.1", "-p", strconv.Itoa(v.port), "FLUSHALL")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		return fmt.Errorf("FLUSHALL failed (%s): %w", strings.TrimSpace(stderr.String()), runErr)
	}
	return nil
}

func (v *ValkeySupervisor) readPIDFile() int {
	raw, err := os.ReadFile(v.pidPath)
	if err != nil {
		return 0
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil || pid <= 0 {
		return 0
	}
	return pid
}