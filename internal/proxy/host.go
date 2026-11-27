package proxy

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"

	"sentra/internal/store"
)

const (
	hostsFilePath   = "/etc/hosts"
	hostsBeginMark  = "# BEGIN SENTRA MANAGED HOSTS"
	hostsEndMark    = "# END SENTRA MANAGED HOSTS"
)

// HostsManager safely synchronizes Sentra project domains in /etc/hosts via pkexec.
type HostsManager struct {
	mu sync.Mutex
}

// NewHostsManager creates a managed /etc/hosts synchronizer.
func NewHostsManager() *HostsManager {
	return &HostsManager{}
}

// SyncProjects updates the delimited Sentra block in /etc/hosts for all active projects.
func (hm *HostsManager) SyncProjects(projects []store.Project) error {
	hm.mu.Lock()
	defer hm.mu.Unlock()

	domainSet := make(map[string]bool)
	for _, p := range projects {
		if !p.IsRunning {
			continue
		}
		d := strings.ToLower(strings.TrimSpace(p.Domain))
		if d != "" {
			domainSet[d] = true
		}
	}

	domains := make([]string, 0, len(domainSet))
	for d := range domainSet {
		domains = append(domains, d)
	}
	sort.Strings(domains)

	currentBytes, err := os.ReadFile(hostsFilePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", hostsFilePath, err)
	}
	currentContent := string(currentBytes)

	baseContent := stripManagedBlock(currentContent)
	updatedContent := baseContent

	if len(domains) > 0 {
		var block strings.Builder
		block.WriteString(hostsBeginMark)
		block.WriteString("\n")
		for _, d := range domains {
			block.WriteString(fmt.Sprintf("127.0.0.1 %s\n", d))
		}
		block.WriteString(hostsEndMark)
		block.WriteString("\n")

		if !strings.HasSuffix(updatedContent, "\n") {
			updatedContent += "\n"
		}
		updatedContent += "\n" + block.String()
	}

	if normalizeNewlines(currentContent) == normalizeNewlines(updatedContent) {
		return nil
	}

	return writeHostsPrivileged(updatedContent)
}

// Clean removes the Sentra managed block from /etc/hosts.
func (hm *HostsManager) Clean() error {
	hm.mu.Lock()
	defer hm.mu.Unlock()

	currentBytes, err := os.ReadFile(hostsFilePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", hostsFilePath, err)
	}
	currentContent := string(currentBytes)
	cleaned := stripManagedBlock(currentContent)

	if normalizeNewlines(currentContent) == normalizeNewlines(cleaned) {
		return nil
	}

	return writeHostsPrivileged(cleaned)
}

func stripManagedBlock(content string) string {
	lines := strings.Split(normalizeNewlines(content), "\n")
	var kept []string
	inBlock := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == hostsBeginMark {
			inBlock = true
			continue
		}
		if trimmed == hostsEndMark {
			inBlock = false
			continue
		}
		if !inBlock {
			kept = append(kept, line)
		}
	}

	result := strings.TrimRight(strings.Join(kept, "\n"), "\n")
	return result + "\n"
}

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func writeHostsPrivileged(content string) error {
	tmpFile, err := os.CreateTemp("", "sentra-hosts-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary hosts file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temporary hosts file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temporary hosts file: %w", err)
	}

	// Overwriting in place preserves existing /etc/hosts permissions and Fedora SELinux net_conf_t label.
	cmd := exec.Command("pkexec", "sh", "-c", `cat "$1" > /etc/hosts`, "_", tmpPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(output))
		if msg != "" {
			return fmt.Errorf("update /etc/hosts failed (%s): %w", msg, err)
		}
		return fmt.Errorf("update /etc/hosts failed: %w", err)
	}

	return nil
}