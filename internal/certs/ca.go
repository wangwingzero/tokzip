package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const CAName = "TokZip Local WAN Accelerator CA"

var caFilesMu sync.RWMutex

var DefaultAllowedDomains = []string{
	"daily-cloudcode-pa.googleapis.com",
	"cloudcode-pa.googleapis.com",
	"generativelanguage.googleapis.com",
}

var DefaultServerAllowedDomains = []string{
	"daily-cloudcode-pa.googleapis.com",
	"cloudcode-pa.googleapis.com",
	"generativelanguage.googleapis.com",
	"api.openai.com",
	"api.anthropic.com",
}

// NormalizeDomains trims, lowercases, deduplicates, and filters invalid domain patterns
// (empty, whitespace, wildcard '*', path '/', port ':', or IP literals).
// Returns a copy of DefaultAllowedDomains if no valid domains remain.
func NormalizeDomains(domains []string) []string {
	out := make([]string, 0, len(domains))
	seen := make(map[string]struct{}, len(domains))
	for _, raw := range domains {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" || strings.ContainsAny(s, " \t\r\n*/:") {
			continue
		}
		if net.ParseIP(s) != nil {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		out = append(out, DefaultAllowedDomains...)
	}
	return out
}

type DomainAllowlist struct {
	mu      sync.RWMutex
	domains []string
	set     map[string]struct{}
}

func NewDomainAllowlist(domains []string) *DomainAllowlist {
	norm := NormalizeDomains(domains)
	set := make(map[string]struct{}, len(norm))
	for _, d := range norm {
		set[d] = struct{}{}
	}
	return &DomainAllowlist{
		domains: norm,
		set:     set,
	}
}

func NewExactDomainAllowlist(domains []string) *DomainAllowlist {
	out := make([]string, 0, len(domains))
	set := make(map[string]struct{}, len(domains))
	for _, raw := range domains {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" || strings.ContainsAny(s, " \t\r\n*/:") || net.ParseIP(s) != nil {
			continue
		}
		if _, dup := set[s]; dup {
			continue
		}
		set[s] = struct{}{}
		out = append(out, s)
	}
	return &DomainAllowlist{
		domains: out,
		set:     set,
	}
}

func (a *DomainAllowlist) Allows(host string) bool {
	if a == nil {
		return IsAllowedDomain(host)
	}
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	a.mu.RLock()
	_, ok := a.set[h]
	a.mu.RUnlock()
	return ok
}

func (a *DomainAllowlist) List() []string {
	if a == nil {
		cp := make([]string, len(DefaultAllowedDomains))
		copy(cp, DefaultAllowedDomains)
		return cp
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	cp := make([]string, len(a.domains))
	copy(cp, a.domains)
	return cp
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(host)
	if sh, _, err := net.SplitHostPort(h); err == nil {
		h = sh
	}
	return strings.ToLower(strings.TrimSpace(h))
}

func IsAllowedDomain(host string) bool {
	h := normalizeHost(host)
	for _, d := range DefaultAllowedDomains {
		if h == d {
			return true
		}
	}
	return false
}

type CA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certDER []byte
	allowed *DomainAllowlist
	mu      sync.RWMutex
	cache   map[string]*tls.Certificate
}

func CertDir() (string, error) {
	la := os.Getenv("LOCALAPPDATA")
	if la == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		la = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(la, "tokzip", "certs"), nil
}

func GenerateAndSaveCA(dir string, domains []string, criticalNameConstraints bool) (*CA, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	serial, err := randSerial()
	if err != nil {
		return nil, "", err
	}
	normDomains := NormalizeDomains(domains)
	now := time.Now().Add(-1 * time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   CAName,
			Organization: []string{"TokZip"},
		},
		NotBefore:                   now,
		NotAfter:                    now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: criticalNameConstraints,
		PermittedDNSDomains:         normDomains,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, "", err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, "", err
	}

	cerPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, "", err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := saveCAPair(dir, cerPEM, keyPEM); err != nil {
		return nil, "", err
	}
	return &CA{
		cert:    cert,
		key:     priv,
		certDER: der,
		allowed: NewDomainAllowlist(normDomains),
		cache:   make(map[string]*tls.Certificate),
	}, filepath.Join(dir, "ca.cer"), nil
}

func saveCAPair(dir string, cerPEM, keyPEM []byte) error {
	caFilesMu.Lock()
	defer caFilesMu.Unlock()
	stage := filepath.Join(dir, ".ca-update")
	if err := os.Mkdir(stage, 0o700); err != nil {
		return fmt.Errorf("cannot start CA update: %w", err)
	}
	defer os.Remove(stage)
	stagedCert := filepath.Join(stage, "ca.cer")
	stagedKey := filepath.Join(stage, "ca.key")
	defer os.Remove(stagedCert)
	defer os.Remove(stagedKey)
	if err := os.WriteFile(stagedCert, cerPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(stagedKey, keyPEM, 0o600); err != nil {
		return err
	}

	cerPath := filepath.Join(dir, "ca.cer")
	keyPath := filepath.Join(dir, "ca.key")
	hadCert := false
	for _, path := range []string{cerPath, keyPath} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot replace %s: not a regular file", path)
		}
		if path == cerPath {
			hadCert = true
		}
	}
	backup := filepath.Join(stage, "previous.cer")
	if hadCert {
		if err := os.Rename(cerPath, backup); err != nil {
			return err
		}
	}
	commitErr := os.Rename(stagedCert, cerPath)
	installedCert := commitErr == nil
	if installedCert {
		commitErr = os.Rename(stagedKey, keyPath)
	}
	if commitErr == nil {
		if hadCert {
			_ = os.Remove(backup)
		}
		return nil
	}
	var rollbackErr error
	if hadCert {
		rollbackErr = os.Rename(backup, cerPath)
	} else if installedCert {
		rollbackErr = os.Remove(cerPath)
	}
	if rollbackErr != nil {
		return fmt.Errorf("save CA: %w; rollback failed: %w", commitErr, rollbackErr)
	}
	return commitErr
}

func LoadCA(dir string) (*CA, error) {
	caFilesMu.RLock()
	defer caFilesMu.RUnlock()
	cerPath := filepath.Join(dir, "ca.cer")
	keyPath := filepath.Join(dir, "ca.key")
	cerPEM, err := os.ReadFile(cerPath)
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(cerPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("invalid CA certificate PEM in %s", cerPath)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate %s: %w", cerPath, err)
	}
	if !cert.IsCA || (cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0) {
		return nil, fmt.Errorf("%s is not a signing CA certificate", cerPath)
	}
	kblock, _ := pem.Decode(keyPEM)
	if kblock == nil || kblock.Type != "EC PRIVATE KEY" {
		return nil, fmt.Errorf("invalid CA private key PEM in %s", keyPath)
	}
	priv, err := x509.ParseECPrivateKey(kblock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA private key %s: %w", keyPath, err)
	}
	if !priv.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("CA certificate %s does not match private key %s", cerPath, keyPath)
	}
	return &CA{
		cert:    cert,
		key:     priv,
		certDER: block.Bytes,
		allowed: NewDomainAllowlist(cert.PermittedDNSDomains),
		cache:   make(map[string]*tls.Certificate),
	}, nil
}

func (c *CA) PermittedDomains() []string {
	if c == nil || c.allowed == nil {
		cp := make([]string, len(DefaultAllowedDomains))
		copy(cp, DefaultAllowedDomains)
		return cp
	}
	return c.allowed.List()
}

func (c *CA) AllowsDomain(host string) bool {
	if c == nil || c.allowed == nil {
		return IsAllowedDomain(host)
	}
	return c.allowed.Allows(host)
}

func (c *CA) CertForDomain(host string) (*tls.Certificate, error) {
	host = normalizeHost(host)
	if !c.AllowsDomain(host) {
		return nil, fmt.Errorf("domain not in allowlist: %s", host)
	}
	c.mu.RLock()
	if tc, ok := c.cache[host]; ok {
		c.mu.RUnlock()
		return tc, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if tc, ok := c.cache[host]; ok {
		return tc, nil
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := randSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now().Add(-1 * time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: host,
		},
		NotBefore:             now,
		NotAfter:              now.Add(825 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &priv.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	tc := &tls.Certificate{
		Certificate: [][]byte{der, c.certDER},
		PrivateKey:  priv,
		Leaf:        leaf,
	}
	c.cache[host] = tc
	return tc, nil
}

func (c *CA) FingerprintSHA256() string {
	sum := sha256.Sum256(c.certDER)
	return fmt.Sprintf("%x", sum[:])
}

// VerifySystemTrust tests whether the OS SystemCertPool trusts leaf certificates signed by ca for testDomain.
func VerifySystemTrust(ca *CA, testDomain string) error {
	if ca == nil {
		return fmt.Errorf("ca is nil")
	}
	doms := ca.PermittedDomains()
	if testDomain == "" {
		if len(doms) > 0 {
			testDomain = doms[0]
		} else {
			testDomain = DefaultAllowedDomains[0]
		}
	}
	leafCert, err := ca.CertForDomain(testDomain)
	if err != nil {
		return err
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{*leafCert},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		return err
	}
	defer ln.Close()

	errCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		defer conn.Close()
		tc := conn.(*tls.Conn)
		errCh <- tc.Handshake()
	}()

	// Verify against SystemCertPool (no InsecureSkipVerify, no custom RootCAs)
	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		ServerName: testDomain,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		return fmt.Errorf("client SystemCertPool tls.Dial failed: %w (server err: %v)", err, <-errCh)
	}
	_ = conn.Close()
	if serr := <-errCh; serr != nil {
		return fmt.Errorf("server handshake error: %w", serr)
	}
	return nil
}

func randSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	return rand.Int(rand.Reader, limit)
}
