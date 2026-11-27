package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sentra/internal/config"
	"sentra/internal/store"
)

// ProgressEvent reports real-time installation progress to the UI.
type ProgressEvent struct {
	Channel  string
	Stage    string
	Fraction float64
	Detail   string
	Err      error
}

// ProgressFunc receives installation progress updates.
type ProgressFunc func(ProgressEvent)

// Installer handles atomic runtime downloads, SHA-256 verification, symlink swaps, rollbacks, and removal.
type Installer struct {
	cfg        *config.Config
	store      *store.Store
	registry   *Registry
	supervisor *Supervisor
	client     *http.Client

	mu       sync.Mutex
	inFlight map[string]bool
}

// NewInstaller creates a runtime package manager bound to Sentra's XDG layout.
func NewInstaller(cfg *config.Config, st *store.Store, reg *Registry, sup *Supervisor) *Installer {
	return &Installer{
		cfg:        cfg,
		store:      st,
		registry:   reg,
		supervisor: sup,
		client: &http.Client{
			Timeout: 15 * time.Minute,
		},
		inFlight: make(map[string]bool),
	}
}

// IsBusy reports whether an install or upgrade operation is currently active for channel.
func (inst *Installer) IsBusy(channel string) bool {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.inFlight[channel]
}

func (inst *Installer) acquireChannel(channel string) bool {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.inFlight[channel] {
		return false
	}
	inst.inFlight[channel] = true
	return true
}

func (inst *Installer) releaseChannel(channel string) {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	delete(inst.inFlight, channel)
}

// CheckAllUpdates queries upstream manifests for all registered runtime slots and updates SQLite.
func (inst *Installer) CheckAllUpdates(ctx context.Context) (int, error) {
	runtimes, err := inst.store.ListRuntimes()
	if err != nil {
		return 0, err
	}

	updatesAvailable := 0
	var firstErr error

	for _, rt := range runtimes {
		artifact, err := inst.registry.ResolveLatest(ctx, rt.Kind, rt.Channel)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", rt.DisplayName, err)
			}
			continue
		}

		if err := inst.store.UpdateRuntimeLatestVersion(rt.Channel, artifact.Version); err != nil {
			return updatesAvailable, err
		}

		if rt.Installed && compareSemver(artifact.Version, rt.InstalledVersion) > 0 {
			updatesAvailable++
		}
	}

	return updatesAvailable, firstErr
}

// InstallOrUpgrade downloads, verifies, extracts, and atomically activates the latest release for channel.
func (inst *Installer) InstallOrUpgrade(ctx context.Context, channel string, onProgress ProgressFunc) error {
	if !inst.acquireChannel(channel) {
		return fmt.Errorf("operation already in progress for channel %s", channel)
	}
	defer inst.releaseChannel(channel)

	emit := func(stage string, fraction float64, detail string, err error) {
		if onProgress != nil {
			onProgress(ProgressEvent{
				Channel:  channel,
				Stage:    stage,
				Fraction: fraction,
				Detail:   detail,
				Err:      err,
			})
		}
	}

	rt, err := inst.store.GetRuntimeByChannel(channel)
	if err != nil {
		emit("error", 0, err.Error(), err)
		return err
	}
	if rt == nil {
		err := fmt.Errorf("unknown runtime channel: %s", channel)
		emit("error", 0, err.Error(), err)
		return err
	}

	emit("resolving", 0.05, fmt.Sprintf("Querying upstream manifest for %s...", rt.DisplayName), nil)
	artifact, err := inst.registry.ResolveLatest(ctx, rt.Kind, rt.Channel)
	if err != nil {
		emit("error", 0, err.Error(), err)
		return err
	}

	_ = inst.store.UpdateRuntimeLatestVersion(rt.Channel, artifact.Version)

	primaryArchive := filepath.Join(inst.cfg.Paths.DownloadsDir, artifact.Filename)
	emit("downloading", 0.10, fmt.Sprintf("Downloading %s...", artifact.Filename), nil)

	if err := inst.downloadFile(ctx, artifact.PrimaryURL, primaryArchive, func(frac float64, readBytes, totalBytes int64) {
		overall := 0.10 + (frac * 0.45)
		detail := fmt.Sprintf("Downloading %s (%.1f MB)", artifact.Filename, float64(readBytes)/(1024*1024))
		if totalBytes > 0 {
			detail = fmt.Sprintf(
				"Downloading %s (%.1f / %.1f MB)",
				artifact.Filename,
				float64(readBytes)/(1024*1024),
				float64(totalBytes)/(1024*1024),
			)
		}
		emit("downloading", overall, detail, nil)
	}); err != nil {
		emit("error", 0, err.Error(), err)
		return err
	}

	var secondaryArchive string
	if artifact.SecondaryURL != "" {
		secondaryArchive = filepath.Join(inst.cfg.Paths.DownloadsDir, artifact.SecondaryFilename)
		emit("downloading", 0.56, fmt.Sprintf("Downloading %s...", artifact.SecondaryFilename), nil)
		if err := inst.downloadFile(ctx, artifact.SecondaryURL, secondaryArchive, func(frac float64, readBytes, totalBytes int64) {
			overall := 0.56 + (frac * 0.22)
			detail := fmt.Sprintf("Downloading %s (%.1f MB)", artifact.SecondaryFilename, float64(readBytes)/(1024*1024))
			if totalBytes > 0 {
				detail = fmt.Sprintf(
					"Downloading %s (%.1f / %.1f MB)",
					artifact.SecondaryFilename,
					float64(readBytes)/(1024*1024),
					float64(totalBytes)/(1024*1024),
				)
			}
			emit("downloading", overall, detail, nil)
		}); err != nil {
			emit("error", 0, err.Error(), err)
			return err
		}
	}

	emit("verifying", 0.80, "Verifying SHA-256 integrity...", nil)
	if err := inst.verifyChecksum(ctx, artifact, primaryArchive); err != nil {
		emit("error", 0, err.Error(), err)
		return err
	}

	channelDir := inst.channelBaseDir(rt.Kind, rt.Channel)
	if err := os.MkdirAll(channelDir, 0o755); err != nil {
		emit("error", 0, err.Error(), err)
		return fmt.Errorf("create channel directory: %w", err)
	}

	stagingDir := filepath.Join(channelDir, fmt.Sprintf(".staging-v%s", artifact.Version))
	_ = os.RemoveAll(stagingDir)
	if err := os.MkdirAll(filepath.Join(stagingDir, "bin"), 0o755); err != nil {
		emit("error", 0, err.Error(), err)
		return fmt.Errorf("create staging bin directory: %w", err)
	}

	emit("extracting", 0.86, fmt.Sprintf("Extracting %s v%s...", rt.DisplayName, artifact.Version), nil)
	if err := inst.stagePayload(rt.Kind, artifact, primaryArchive, secondaryArchive, stagingDir); err != nil {
		_ = os.RemoveAll(stagingDir)
		emit("error", 0, err.Error(), err)
		return err
	}

	emit("activating", 0.94, "Activating runtime via atomic symlink swap...", nil)
	wasRunning := rt.WorkerRunning
	if wasRunning && inst.supervisor != nil {
		_ = inst.supervisor.StopPHPWorker(rt.Channel)
	}

	targetVersionDir := filepath.Join(channelDir, fmt.Sprintf("v%s", artifact.Version))
	if err := os.RemoveAll(targetVersionDir); err != nil {
		_ = os.RemoveAll(stagingDir)
		emit("error", 0, err.Error(), err)
		return fmt.Errorf("clear existing target version directory: %w", err)
	}

	if err := os.Rename(stagingDir, targetVersionDir); err != nil {
		_ = os.RemoveAll(stagingDir)
		emit("error", 0, err.Error(), err)
		return fmt.Errorf("promote staged runtime directory: %w", err)
	}

	previousVersion := ""
	currentLink := filepath.Join(channelDir, "current")
	if existingTarget, err := os.Readlink(currentLink); err == nil {
		base := filepath.Base(existingTarget)
		if strings.HasPrefix(base, "v") && base != fmt.Sprintf("v%s", artifact.Version) {
			if _, statErr := os.Stat(filepath.Join(channelDir, base)); statErr == nil {
				previousVersion = strings.TrimPrefix(base, "v")
				if err := atomicSymlink(base, filepath.Join(channelDir, "previous")); err != nil {
					emit("error", 0, err.Error(), err)
					return err
				}
			}
		}
	}

	if err := atomicSymlink(fmt.Sprintf("v%s", artifact.Version), currentLink); err != nil {
		emit("error", 0, err.Error(), err)
		return err
	}

	binaryPath := inst.primaryBinaryPath(rt.Kind, channelDir)
	sizeMB := calculateDirSizeMB(targetVersionDir)

	if err := inst.store.UpdateRuntimeInstallState(
		rt.Channel,
		true,
		artifact.Version,
		previousVersion,
		binaryPath,
		sizeMB,
	); err != nil {
		emit("error", 0, err.Error(), err)
		return err
	}

	if rt.Kind == "php" && inst.supervisor != nil {
		_ = inst.supervisor.EnsurePHPConfig(rt.Channel)
		if wasRunning {
			_ = inst.supervisor.StartPHPWorker(rt.Channel)
		}
	}

	_ = os.Remove(primaryArchive)
	if secondaryArchive != "" {
		_ = os.Remove(secondaryArchive)
	}

	emit("completed", 1.0, fmt.Sprintf("%s v%s installed", rt.DisplayName, artifact.Version), nil)
	return nil
}

// Rollback swaps the current symlink back to the previous installed version atomically.
func (inst *Installer) Rollback(channel string) error {
	if !inst.acquireChannel(channel) {
		return fmt.Errorf("operation already in progress for channel %s", channel)
	}
	defer inst.releaseChannel(channel)

	rt, err := inst.store.GetRuntimeByChannel(channel)
	if err != nil {
		return err
	}
	if rt == nil || !rt.Installed {
		return fmt.Errorf("runtime %s is not installed", channel)
	}

	channelDir := inst.channelBaseDir(rt.Kind, rt.Channel)
	prevLink := filepath.Join(channelDir, "previous")
	currLink := filepath.Join(channelDir, "current")

	prevTarget, err := os.Readlink(prevLink)
	if err != nil {
		return fmt.Errorf("no previous version available for rollback: %w", err)
	}
	currTarget, err := os.Readlink(currLink)
	if err != nil {
		return fmt.Errorf("read current runtime symlink: %w", err)
	}

	prevDir := filepath.Join(channelDir, filepath.Base(prevTarget))
	if _, err := os.Stat(prevDir); err != nil {
		return fmt.Errorf("previous runtime directory missing: %w", err)
	}

	wasRunning := rt.WorkerRunning
	if wasRunning && inst.supervisor != nil {
		_ = inst.supervisor.StopPHPWorker(rt.Channel)
	}

	if err := atomicSymlink(filepath.Base(prevTarget), currLink); err != nil {
		return err
	}
	if err := atomicSymlink(filepath.Base(currTarget), prevLink); err != nil {
		return err
	}

	newInstalledVer := strings.TrimPrefix(filepath.Base(prevTarget), "v")
	newPrevVer := strings.TrimPrefix(filepath.Base(currTarget), "v")
	binaryPath := inst.primaryBinaryPath(rt.Kind, channelDir)
	sizeMB := calculateDirSizeMB(prevDir)

	if err := inst.store.UpdateRuntimeInstallState(
		rt.Channel,
		true,
		newInstalledVer,
		newPrevVer,
		binaryPath,
		sizeMB,
	); err != nil {
		return err
	}

	if wasRunning && rt.Kind == "php" && inst.supervisor != nil {
		_ = inst.supervisor.StartPHPWorker(rt.Channel)
	}

	return nil
}

// Uninstall stops active workers for channel, deletes its runtime directory, and resets SQLite state.
func (inst *Installer) Uninstall(channel string) error {
	if !inst.acquireChannel(channel) {
		return fmt.Errorf("operation already in progress for channel %s", channel)
	}
	defer inst.releaseChannel(channel)

	rt, err := inst.store.GetRuntimeByChannel(channel)
	if err != nil {
		return err
	}
	if rt == nil {
		return fmt.Errorf("unknown runtime channel: %s", channel)
	}

	if rt.Kind == "php" && inst.supervisor != nil {
		_ = inst.supervisor.StopPHPWorker(rt.Channel)
	}

	channelDir := inst.channelBaseDir(rt.Kind, rt.Channel)
	if err := os.RemoveAll(channelDir); err != nil {
		return fmt.Errorf("remove runtime directory %s: %w", channelDir, err)
	}

	return inst.store.UpdateRuntimeInstallState(rt.Channel, false, "", "", "", 0)
}

// ReconcileOnStartup synchronizes SQLite runtime installation rows with the filesystem state.
func (inst *Installer) ReconcileOnStartup() error {
	runtimes, err := inst.store.ListRuntimes()
	if err != nil {
		return err
	}

	for _, rt := range runtimes {
		channelDir := inst.channelBaseDir(rt.Kind, rt.Channel)
		currentLink := filepath.Join(channelDir, "current")
		target, err := os.Readlink(currentLink)
		if err != nil {
			if rt.Installed {
				_ = inst.store.UpdateRuntimeInstallState(rt.Channel, false, "", "", "", 0)
			}
			continue
		}

		targetDir := filepath.Join(channelDir, filepath.Base(target))
		if _, statErr := os.Stat(targetDir); statErr != nil {
			_ = inst.store.UpdateRuntimeInstallState(rt.Channel, false, "", "", "", 0)
			continue
		}

		installedVer := strings.TrimPrefix(filepath.Base(target), "v")
		prevVer := ""
		if prevTarget, prevErr := os.Readlink(filepath.Join(channelDir, "previous")); prevErr == nil {
			prevBase := filepath.Base(prevTarget)
			if _, pStat := os.Stat(filepath.Join(channelDir, prevBase)); pStat == nil {
				prevVer = strings.TrimPrefix(prevBase, "v")
			}
		}

		binPath := inst.primaryBinaryPath(rt.Kind, channelDir)
		sizeMB := calculateDirSizeMB(targetDir)
		_ = inst.store.UpdateRuntimeInstallState(rt.Channel, true, installedVer, prevVer, binPath, sizeMB)
	}

	return nil
}

func (inst *Installer) channelBaseDir(kind, channel string) string {
	switch kind {
	case "php":
		return filepath.Join(inst.cfg.Paths.PHPRuntimesDir, channel)
	case "composer":
		return filepath.Join(inst.cfg.Paths.ComposerDir, channel)
	case "node":
		return filepath.Join(inst.cfg.Paths.NodeRuntimesDir, channel)
	default:
		return filepath.Join(inst.cfg.Paths.RuntimesDir, channel)
	}
}

func (inst *Installer) primaryBinaryPath(kind, channelDir string) string {
	switch kind {
	case "php":
		return filepath.Join(channelDir, "current", "bin", "php")
	case "composer":
		return filepath.Join(channelDir, "current", "bin", "composer.phar")
	case "node":
		return filepath.Join(channelDir, "current", "bin", "node")
	default:
		return filepath.Join(channelDir, "current", "bin")
	}
}

func (inst *Installer) downloadFile(
	ctx context.Context,
	url string,
	destPath string,
	onChunk func(fraction float64, readBytes, totalBytes int64),
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create request for %s: %w", url, err)
	}

	resp, err := inst.client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s failed with HTTP %d", url, resp.StatusCode)
	}

	tmpPath := destPath + ".part"
	out, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create download file %s: %w", tmpPath, err)
	}

	total := resp.ContentLength
	var downloaded int64
	buf := make([]byte, 64*1024)
	lastReport := time.Now()

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				_ = out.Close()
				_ = os.Remove(tmpPath)
				return fmt.Errorf("write download chunk: %w", writeErr)
			}
			downloaded += int64(n)

			if onChunk != nil && time.Since(lastReport) >= 120*time.Millisecond {
				frac := 0.0
				if total > 0 {
					frac = float64(downloaded) / float64(total)
					if frac > 1.0 {
						frac = 1.0
					}
				}
				onChunk(frac, downloaded, total)
				lastReport = time.Now()
			}
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("stream download %s: %w", url, readErr)
		}
	}

	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close download file: %w", err)
	}

	if onChunk != nil {
		onChunk(1.0, downloaded, total)
	}

	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("finalize download %s: %w", destPath, err)
	}

	return nil
}

func (inst *Installer) verifyChecksum(ctx context.Context, artifact *ReleaseArtifact, filePath string) error {
	actualHash, err := computeFileSHA256(filePath)
	if err != nil {
		return err
	}

	if artifact.ChecksumURL == "" {
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.ChecksumURL, nil)
	if err != nil {
		return fmt.Errorf("build checksum request: %w", err)
	}

	resp, err := inst.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch checksum manifest: %w", err)
	}
	defer resp.Body.Close()

	// static-php.dev does not publish .sha256 sidecars for all builds; enforce when available.
	if resp.StatusCode == http.StatusNotFound && artifact.Kind == "php" {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("checksum manifest returned HTTP %d", resp.StatusCode)
	}

	manifestBytes, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return fmt.Errorf("read checksum manifest: %w", err)
	}

	expectedHash, err := extractExpectedSHA256(string(manifestBytes), artifact.Filename)
	if err != nil {
		return err
	}

	if !strings.EqualFold(actualHash, expectedHash) {
		return fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", artifact.Filename, expectedHash, actualHash)
	}

	return nil
}

func extractExpectedSHA256(manifest, filename string) (string, error) {
	lines := strings.Split(strings.TrimSpace(manifest), "\n")
	if len(lines) == 1 {
		fields := strings.Fields(lines[0])
		if len(fields) >= 1 && len(fields[0]) == 64 {
			return fields[0], nil
		}
	}

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && len(fields[0]) == 64 {
			target := strings.TrimPrefix(fields[1], "*")
			if target == filename {
				return fields[0], nil
			}
		}
	}

	return "", fmt.Errorf("checksum entry not found for %s", filename)
}

func computeFileSHA256(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open file for SHA-256: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash file %s: %w", filePath, err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func (inst *Installer) stagePayload(
	kind string,
	artifact *ReleaseArtifact,
	primaryArchive string,
	secondaryArchive string,
	stagingDir string,
) error {
	switch kind {
	case "php":
		binDir := filepath.Join(stagingDir, "bin")
		if err := extractTarGzBinaries(primaryArchive, binDir); err != nil {
			return fmt.Errorf("extract PHP CLI archive: %w", err)
		}
		if err := extractTarGzBinaries(secondaryArchive, binDir); err != nil {
			return fmt.Errorf("extract PHP-FPM archive: %w", err)
		}
		for _, tool := range []string{"php", "php-fpm"} {
			toolPath := filepath.Join(binDir, tool)
			if _, err := os.Stat(toolPath); err != nil {
				return fmt.Errorf("missing expected binary %s after extraction", tool)
			}
			_ = os.Chmod(toolPath, 0o755)
		}
		return nil

	case "composer":
		binDir := filepath.Join(stagingDir, "bin")
		pharDest := filepath.Join(binDir, "composer.phar")
		if err := copyFile(primaryArchive, pharDest, 0o755); err != nil {
			return fmt.Errorf("stage composer.phar: %w", err)
		}

		wrapperPath := filepath.Join(binDir, "composer")
		defaultPHP := filepath.Join(inst.cfg.Paths.PHPRuntimesDir, inst.cfg.DefaultPHPChannel, "current", "bin", "php")
		wrapperScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
PHP_BIN="%s"
if [[ ! -x "$PHP_BIN" ]]; then
    PHP_BIN="$(command -v php || true)"
fi
if [[ -z "$PHP_BIN" ]]; then
    echo "Sentra: No PHP runtime installed for Composer." >&2
    exit 1
fi
exec "$PHP_BIN" "%s" "$@"
`, defaultPHP, filepath.Join(inst.cfg.Paths.ComposerDir, artifact.Channel, "current", "bin", "composer.phar"))

		if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0o755); err != nil {
			return fmt.Errorf("write composer wrapper script: %w", err)
		}
		return nil

	case "node":
		return extractTarXzStripTop(primaryArchive, stagingDir)

	default:
		return fmt.Errorf("unsupported staging kind: %s", kind)
	}
}

func extractTarGzBinaries(archivePath, destBinDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		base := filepath.Base(hdr.Name)
		if base == "" || base == "." || base == ".." {
			continue
		}

		outPath := filepath.Join(destBinDir, base)
		outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(outFile, tr); err != nil {
			_ = outFile.Close()
			return err
		}
		if err := outFile.Close(); err != nil {
			return err
		}
	}

	return nil
}

func extractTarXzStripTop(archivePath, destDir string) error {
	cmd := exec.Command("xz", "-dc", archivePath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open xz pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start xz decompression: %w", err)
	}

	tr := tar.NewReader(stdout)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = cmd.Wait()
			return fmt.Errorf("read tar stream: %w", err)
		}

		cleanName := filepath.Clean(hdr.Name)
		slashIdx := strings.IndexByte(cleanName, '/')
		if slashIdx < 0 || slashIdx == len(cleanName)-1 {
			continue
		}
		relPath := cleanName[slashIdx+1:]
		if relPath == "." || strings.HasPrefix(relPath, "..") {
			continue
		}

		targetPath := filepath.Join(destDir, relPath)
		if !strings.HasPrefix(targetPath, filepath.Clean(destDir)+string(os.PathSeparator)) {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				_ = cmd.Wait()
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				_ = cmd.Wait()
				return err
			}
			mode := os.FileMode(hdr.Mode)
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				_ = cmd.Wait()
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				_ = cmd.Wait()
				return err
			}
			if err := f.Close(); err != nil {
				_ = cmd.Wait()
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				_ = cmd.Wait()
				return err
			}
			_ = os.Remove(targetPath)
			if err := os.Symlink(hdr.Linkname, targetPath); err != nil {
				_ = cmd.Wait()
				return err
			}
		}
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("xz decompression failed (%s): %w", strings.TrimSpace(stderr.String()), err)
	}

	return nil
}

func atomicSymlink(target, linkPath string) error {
	tmpLink := linkPath + ".tmp"
	_ = os.Remove(tmpLink)
	if err := os.Symlink(target, tmpLink); err != nil {
		return fmt.Errorf("create temporary symlink %s -> %s: %w", tmpLink, target, err)
	}
	if err := os.Rename(tmpLink, linkPath); err != nil {
		_ = os.Remove(tmpLink)
		return fmt.Errorf("atomically replace symlink %s: %w", linkPath, err)
	}
	return nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func calculateDirSizeMB(dir string) int {
	var totalBytes int64
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			totalBytes += info.Size()
		}
		return nil
	})
	mb := int(totalBytes / (1024 * 1024))
	if mb == 0 && totalBytes > 0 {
		return 1
	}
	return mb
}