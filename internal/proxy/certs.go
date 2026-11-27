package proxy

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sentra/internal/config"
)

const systemCAAnchorPath = "/etc/pki/ca-trust/source/anchors/sentra-root-ca.crt"

// CertManager manages Sentra's Local Root CA and dynamic per-domain leaf certificates.
type CertManager struct {
	cfg      *config.Config
	rootCert *x509.Certificate
	rootKey  *ecdsa.PrivateKey

	mu        sync.RWMutex
	leafCache map[string]*tls.Certificate
}

// NewCertManager initializes the certificate authority manager and ensures the Root CA exists.
func NewCertManager(cfg *config.Config) (*CertManager, error) {
	cm := &CertManager{
		cfg:       cfg,
		leafCache: make(map[string]*tls.Certificate),
	}
	if err := cm.EnsureRootCA(); err != nil {
		return nil, err
	}
	return cm, nil
}

// EnsureRootCA loads an existing Local Root CA or generates a new ECDSA P-256 CA on first launch.
func (cm *CertManager) EnsureRootCA() error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	if err := os.MkdirAll(cm.cfg.Paths.CertsDir, 0o755); err != nil {
		return fmt.Errorf("create certs directory: %w", err)
	}
	if err := os.MkdirAll(cm.cfg.Paths.DomainCertsDir, 0o755); err != nil {
		return fmt.Errorf("create domain certs directory: %w", err)
	}

	certPEM, certErr := os.ReadFile(cm.cfg.Paths.RootCACert)
	keyPEM, keyErr := os.ReadFile(cm.cfg.Paths.RootCAKey)

	if certErr == nil && keyErr == nil {
		certBlock, _ := pem.Decode(certPEM)
		keyBlock, _ := pem.Decode(keyPEM)
		if certBlock != nil && keyBlock != nil {
			parsedCert, err := x509.ParseCertificate(certBlock.Bytes)
			parsedKey, keyParseErr := x509.ParseECPrivateKey(keyBlock.Bytes)
			if err == nil && keyParseErr == nil && time.Now().Before(parsedCert.NotAfter) {
				cm.rootCert = parsedCert
				cm.rootKey = parsedKey
				return nil
			}
		}
	}

	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate Root CA key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return fmt.Errorf("generate Root CA serial: %w", err)
	}

	now := time.Now().Add(-1 * time.Hour)
	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   "Sentra Local Development Root CA",
			Organization: []string{"Sentra Development Suite"},
		},
		NotBefore:             now,
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, template, template, &privKey.PublicKey, privKey)
	if err != nil {
		return fmt.Errorf("sign Root CA certificate: %w", err)
	}

	parsedCA, err := x509.ParseCertificate(derBytes)
	if err != nil {
		return fmt.Errorf("parse generated Root CA: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return fmt.Errorf("marshal Root CA private key: %w", err)
	}

	outCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	outKey := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.WriteFile(cm.cfg.Paths.RootCACert, outCert, 0o644); err != nil {
		return fmt.Errorf("write Root CA certificate: %w", err)
	}
	if err := os.WriteFile(cm.cfg.Paths.RootCAKey, outKey, 0o600); err != nil {
		return fmt.Errorf("write Root CA private key: %w", err)
	}

	cm.rootCert = parsedCA
	cm.rootKey = privKey
	return nil
}

// GetCertificate resolves or dynamically issues a leaf TLS certificate for the requested SNI server name.
func (cm *CertManager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	serverName := strings.ToLower(strings.TrimSpace(hello.ServerName))
	if serverName == "" {
		serverName = "localhost"
	}
	return cm.LoadOrIssueDomainCert(serverName)
}

// LoadOrIssueDomainCert returns a cached or newly signed leaf certificate for domain.
func (cm *CertManager) LoadOrIssueDomainCert(domain string) (*tls.Certificate, error) {
	cleanDomain := strings.ToLower(strings.TrimSpace(domain))
	if cleanDomain == "" {
		cleanDomain = "localhost"
	}

	cm.mu.RLock()
	if cached, ok := cm.leafCache[cleanDomain]; ok {
		cm.mu.RUnlock()
		return cached, nil
	}
	cm.mu.RUnlock()

	cm.mu.Lock()
	defer cm.mu.Unlock()

	if cached, ok := cm.leafCache[cleanDomain]; ok {
		return cached, nil
	}

	safeName := strings.ReplaceAll(cleanDomain, "*", "_wildcard_")
	certFile := filepath.Join(cm.cfg.Paths.DomainCertsDir, safeName+".crt")
	keyFile := filepath.Join(cm.cfg.Paths.DomainCertsDir, safeName+".key")

	if pair, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		if len(pair.Certificate) > 0 {
			if leaf, parseErr := x509.ParseCertificate(pair.Certificate[0]); parseErr == nil {
				if time.Now().Add(7 * 24 * time.Hour).Before(leaf.NotAfter) {
					cm.leafCache[cleanDomain] = &pair
					return &pair, nil
				}
			}
		}
	}

	if cm.rootCert == nil || cm.rootKey == nil {
		return nil, fmt.Errorf("Root CA is not initialized")
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key for %s: %w", cleanDomain, err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, fmt.Errorf("generate leaf serial: %w", err)
	}

	now := time.Now().Add(-1 * time.Hour)
	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   cleanDomain,
			Organization: []string{"Sentra Local Site"},
		},
		NotBefore:             now,
		NotAfter:              now.AddDate(2, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	if ip := net.ParseIP(cleanDomain); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{cleanDomain}
		if !strings.HasPrefix(cleanDomain, "*.") {
			template.DNSNames = append(template.DNSNames, "*."+cleanDomain)
		}
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, template, cm.rootCert, &leafKey.PublicKey, cm.rootKey)
	if err != nil {
		return nil, fmt.Errorf("sign leaf certificate for %s: %w", cleanDomain, err)
	}

	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return nil, fmt.Errorf("marshal leaf private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.WriteFile(certFile, certPEM, 0o644); err != nil {
		return nil, fmt.Errorf("write domain certificate: %w", err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write domain private key: %w", err)
	}

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load issued key pair: %w", err)
	}

	cm.leafCache[cleanDomain] = &pair
	return &pair, nil
}

// IsSystemTrusted checks whether Sentra's Root CA is installed in Fedora's system trust anchors.
func (cm *CertManager) IsSystemTrusted() bool {
	localBytes, err := os.ReadFile(cm.cfg.Paths.RootCACert)
	if err != nil {
		return false
	}
	sysBytes, err := os.ReadFile(systemCAAnchorPath)
	if err != nil {
		return false
	}
	return bytes.Equal(bytes.TrimSpace(localBytes), bytes.TrimSpace(sysBytes))
}

// InstallSystemTrust copies the Local Root CA into Fedora's CA trust store via pkexec and updates trust.
func (cm *CertManager) InstallSystemTrust() error {
	if err := cm.EnsureRootCA(); err != nil {
		return err
	}

	cmd := exec.Command(
		"pkexec",
		"sh",
		"-c",
		`install -D -m 0644 "$1" "$2" && update-ca-trust`,
		"_",
		cm.cfg.Paths.RootCACert,
		systemCAAnchorPath,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(output))
		if msg != "" {
			return fmt.Errorf("system CA trust failed (%s): %w", msg, err)
		}
		return fmt.Errorf("system CA trust failed: %w", err)
	}
	return nil
}

// RemoveSystemTrust removes Sentra's Root CA from Fedora's CA trust store via pkexec.
func (cm *CertManager) RemoveSystemTrust() error {
	if _, err := os.Stat(systemCAAnchorPath); os.IsNotExist(err) {
		return nil
	}

	cmd := exec.Command(
		"pkexec",
		"sh",
		"-c",
		`rm -f "$1" && update-ca-trust`,
		"_",
		systemCAAnchorPath,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(output))
		if msg != "" {
			return fmt.Errorf("remove system CA trust failed (%s): %w", msg, err)
		}
		return fmt.Errorf("remove system CA trust failed: %w", err)
	}
	return nil
}