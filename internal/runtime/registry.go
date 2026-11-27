package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	composerVersionsURL = "https://getcomposer.org/versions"
	nodeDistIndexURL    = "https://nodejs.org/dist/index.json"
	sentraUserAgent     = "Sentra/1.0.0 (Fedora Linux x86_64)"
)

var staticPHPDirectories = []string{
	"https://dl.static-php.dev/static-php-cli/common/",
	"https://dl.static-php.dev/static-php-cli/bulk/",
}

// ReleaseArtifact describes an upstream runtime release and its download targets.
type ReleaseArtifact struct {
	Kind              string
	Channel           string
	Version           string
	PrimaryURL        string
	SecondaryURL      string
	ChecksumURL       string
	Filename          string
	SecondaryFilename string
}

// Registry queries upstream release manifests for PHP, Composer, and Node.js.
type Registry struct {
	client *http.Client
}

// NewRegistry creates an upstream version discovery client.
func NewRegistry() *Registry {
	return &Registry{
		client: &http.Client{
			Timeout: 25 * time.Second,
		},
	}
}

// ResolveLatest queries upstream sources for the newest release matching kind and channel.
func (r *Registry) ResolveLatest(ctx context.Context, kind, channel string) (*ReleaseArtifact, error) {
	switch kind {
	case "php":
		return r.resolveLatestPHP(ctx, channel)
	case "composer":
		return r.resolveLatestComposer(ctx, channel)
	case "node":
		return r.resolveLatestNode(ctx, channel)
	default:
		return nil, fmt.Errorf("unsupported runtime kind: %s", kind)
	}
}

func (r *Registry) resolveLatestPHP(ctx context.Context, channel string) (*ReleaseArtifact, error) {
	escapedChannel := regexp.QuoteMeta(channel)
	cliPattern := regexp.MustCompile(`(php-(` + escapedChannel + `\.\d+)-cli-linux-x86_64\.tar\.gz)`)
	fpmPattern := regexp.MustCompile(`(php-(` + escapedChannel + `\.\d+)-fpm-linux-x86_64\.tar\.gz)`)

	var lastErr error
	for _, baseURL := range staticPHPDirectories {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL, nil)
		if err != nil {
			lastErr = fmt.Errorf("build static-php request: %w", err)
			continue
		}
		req.Header.Set("User-Agent", sentraUserAgent)

		resp, err := r.client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("fetch static-php index: %w", err)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("static-php index returned HTTP %d", resp.StatusCode)
			continue
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("read static-php index: %w", err)
			continue
		}

		htmlContent := string(body)
		cliMatches := cliPattern.FindAllStringSubmatch(htmlContent, -1)
		fpmMatches := fpmPattern.FindAllStringSubmatch(htmlContent, -1)

		fpmByVersion := make(map[string]string, len(fpmMatches))
		for _, m := range fpmMatches {
			if len(m) >= 3 {
				fpmByVersion[m[2]] = m[1]
			}
		}

		var bestVersion string
		var bestCLIFile string
		var bestFPMFile string

		for _, m := range cliMatches {
			if len(m) < 3 {
				continue
			}
			file := m[1]
			ver := m[2]
			fpmFile, hasFPM := fpmByVersion[ver]
			if !hasFPM {
				continue
			}
			if bestVersion == "" || compareSemver(ver, bestVersion) > 0 {
				bestVersion = ver
				bestCLIFile = file
				bestFPMFile = fpmFile
			}
		}

		if bestVersion != "" {
			return &ReleaseArtifact{
				Kind:              "php",
				Channel:           channel,
				Version:           bestVersion,
				PrimaryURL:        baseURL + bestCLIFile,
				SecondaryURL:      baseURL + bestFPMFile,
				ChecksumURL:       baseURL + bestCLIFile + ".sha256",
				Filename:          bestCLIFile,
				SecondaryFilename: bestFPMFile,
			}, nil
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no matching static-php CLI+FPM release found for channel %s", channel)
}

type composerVersionsPayload struct {
	Stable []struct {
		Path    string `json:"path"`
		Version string `json:"version"`
	} `json:"stable"`
}

func (r *Registry) resolveLatestComposer(ctx context.Context, channel string) (*ReleaseArtifact, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, composerVersionsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build composer versions request: %w", err)
	}
	req.Header.Set("User-Agent", sentraUserAgent)

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch composer versions: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("composer versions endpoint returned HTTP %d", resp.StatusCode)
	}

	var payload composerVersionsPayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode composer versions JSON: %w", err)
	}

	var bestVersion string
	var bestPath string
	for _, entry := range payload.Stable {
		if !strings.HasPrefix(entry.Version, "2.") {
			continue
		}
		if bestVersion == "" || compareSemver(entry.Version, bestVersion) > 0 {
			bestVersion = entry.Version
			bestPath = entry.Path
		}
	}

	if bestVersion == "" {
		return nil, fmt.Errorf("no stable Composer 2 release found")
	}

	pharURL := "https://getcomposer.org" + bestPath
	return &ReleaseArtifact{
		Kind:        "composer",
		Channel:     channel,
		Version:     bestVersion,
		PrimaryURL:  pharURL,
		ChecksumURL: pharURL + ".sha256sum",
		Filename:    fmt.Sprintf("composer-%s.phar", bestVersion),
	}, nil
}

type nodeReleaseEntry struct {
	Version string `json:"version"`
}

func (r *Registry) resolveLatestNode(ctx context.Context, channel string) (*ReleaseArtifact, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nodeDistIndexURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build nodejs index request: %w", err)
	}
	req.Header.Set("User-Agent", sentraUserAgent)

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch nodejs index: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nodejs index returned HTTP %d", resp.StatusCode)
	}

	var entries []nodeReleaseEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode nodejs index JSON: %w", err)
	}

	prefix := "v" + channel + "."
	var bestVersion string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Version, prefix) {
			continue
		}
		cleanVer := strings.TrimPrefix(entry.Version, "v")
		if bestVersion == "" || compareSemver(cleanVer, bestVersion) > 0 {
			bestVersion = cleanVer
		}
	}

	if bestVersion == "" {
		return nil, fmt.Errorf("no Node.js release found for channel %s", channel)
	}

	archiveName := fmt.Sprintf("node-v%s-linux-x64.tar.xz", bestVersion)
	baseURL := fmt.Sprintf("https://nodejs.org/dist/v%s/", bestVersion)

	return &ReleaseArtifact{
		Kind:        "node",
		Channel:     channel,
		Version:     bestVersion,
		PrimaryURL:  baseURL + archiveName,
		ChecksumURL: baseURL + "SHASUMS256.txt",
		Filename:    archiveName,
	}, nil
}

// compareSemver compares dotted numeric version strings (e.g. "8.4.5" vs "8.4.12").
func compareSemver(a, b string) int {
	partsA := strings.Split(strings.TrimPrefix(a, "v"), ".")
	partsB := strings.Split(strings.TrimPrefix(b, "v"), ".")

	maxLen := len(partsA)
	if len(partsB) > maxLen {
		maxLen = len(partsB)
	}

	for i := 0; i < maxLen; i++ {
		var numA, numB int
		if i < len(partsA) {
			numA, _ = strconv.Atoi(partsA[i])
		}
		if i < len(partsB) {
			numB, _ = strconv.Atoi(partsB[i])
		}
		if numA > numB {
			return 1
		}
		if numA < numB {
			return -1
		}
	}
	return 0
}