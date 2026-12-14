package certs

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestGenerateAndSaveCAKeyFailurePreservesCertificate(test *testing.T) {
	for _, previous := range []string{"", "original certificate"} {
		test.Run(previous, func(test *testing.T) {
			dir := test.TempDir()
			certPath := filepath.Join(dir, "ca.cer")
			if previous != "" {
				if err := os.WriteFile(certPath, []byte(previous), 0o644); err != nil {
					test.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "ca.key"), 0o700); err != nil {
				test.Fatal(err)
			}
			if _, _, err := GenerateAndSaveCA(dir, nil, true); err == nil || !strings.Contains(err.Error(), "ca.key") {
				test.Fatalf("expected ca.key write failure, got %v", err)
			}
			current, err := os.ReadFile(certPath)
			if previous == "" {
				if !os.IsNotExist(err) {
					test.Fatalf("failed first save left a certificate: %v", err)
				}
			} else if err != nil || string(current) != previous {
				test.Fatalf("failed replacement changed the certificate: %v", err)
			}
		})
	}
}

func TestGenerateAndSaveCARollsBackLockedKey(test *testing.T) {
	if runtime.GOOS != "windows" {
		test.Skip("requires Windows open-file replacement semantics")
	}
	dir := test.TempDir()
	original, _, err := GenerateAndSaveCA(dir, nil, true)
	if err != nil {
		test.Fatal(err)
	}
	heldKey, err := os.Open(filepath.Join(dir, "ca.key"))
	if err != nil {
		test.Fatal(err)
	}
	defer heldKey.Close()
	if _, _, err := GenerateAndSaveCA(dir, nil, true); err == nil || !strings.Contains(err.Error(), "ca.key") {
		test.Fatalf("expected locked ca.key replacement to fail, got %v", err)
	}
	reloaded, err := LoadCA(dir)
	if err != nil || reloaded.FingerprintSHA256() != original.FingerprintSHA256() {
		test.Fatalf("failed replacement did not preserve the original pair: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		test.Fatalf("unexpected files after rollback: %v, %v", entries, err)
	}
}

func TestGenerateAndSaveCAReplacesBothFiles(test *testing.T) {
	dir := test.TempDir()
	original, _, err := GenerateAndSaveCA(dir, nil, true)
	if err != nil {
		test.Fatal(err)
	}
	replacement, _, err := GenerateAndSaveCA(dir, nil, true)
	if err != nil {
		test.Fatal(err)
	}
	reloaded, err := LoadCA(dir)
	if err != nil || !reloaded.key.PublicKey.Equal(reloaded.cert.PublicKey) || reloaded.FingerprintSHA256() != replacement.FingerprintSHA256() || reloaded.FingerprintSHA256() == original.FingerprintSHA256() {
		test.Fatalf("replacement pair did not reload correctly: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		test.Fatalf("unexpected files after replacement: %v, %v", entries, err)
	}
}

func TestLoadCARejectsMismatchedPair(test *testing.T) {
	dir := test.TempDir()
	other := test.TempDir()
	for _, path := range []string{dir, other} {
		if _, _, err := GenerateAndSaveCA(path, nil, true); err != nil {
			test.Fatal(err)
		}
	}
	otherKey, err := os.ReadFile(filepath.Join(other, "ca.key"))
	if err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.key"), otherKey, 0o600); err != nil {
		test.Fatal(err)
	}
	if _, err := LoadCA(dir); err == nil || !strings.Contains(err.Error(), "ca.cer") || !strings.Contains(err.Error(), "ca.key") || !strings.Contains(err.Error(), "match") {
		test.Fatalf("expected certificate/key mismatch, got %v", err)
	}
}

func TestLoadCARejectsLeafPair(test *testing.T) {
	dir := test.TempDir()
	issuer, certPath, err := GenerateAndSaveCA(dir, nil, true)
	if err != nil {
		test.Fatal(err)
	}
	leaf, err := issuer.CertForDomain(DefaultAllowedDomains[0])
	if err != nil {
		test.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leaf.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Certificate[0]}), 0o644); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		test.Fatal(err)
	}
	if _, err := LoadCA(dir); err == nil || !strings.Contains(err.Error(), "ca.cer") {
		test.Fatalf("expected non-CA certificate error, got %v", err)
	}
}

func TestLoadCAIdentifiesInvalidFile(test *testing.T) {
	for _, file := range []struct{ name, kind string }{{"ca.cer", "CERTIFICATE"}, {"ca.key", "EC PRIVATE KEY"}} {
		test.Run(file.name, func(test *testing.T) {
			dir := test.TempDir()
			if _, _, err := GenerateAndSaveCA(dir, nil, true); err != nil {
				test.Fatal(err)
			}
			path := filepath.Join(dir, file.name)
			original, err := os.ReadFile(path)
			if err != nil {
				test.Fatal(err)
			}
			for _, invalid := range [][]byte{
				[]byte("not PEM"),
				pem.EncodeToMemory(&pem.Block{Type: file.kind, Bytes: []byte("not DER")}),
				bytes.ReplaceAll(original, []byte(file.kind), []byte("WRONG TYPE")),
			} {
				if err := os.WriteFile(path, invalid, 0o600); err != nil {
					test.Fatal(err)
				}
				if _, err := LoadCA(dir); err == nil || !strings.Contains(err.Error(), file.name) {
					test.Errorf("expected invalid %s error, got %v", file.name, err)
				}
			}
		})
	}
}

func TestGenerateAndSaveCADefaultNameConstraints(t *testing.T) {
	dir := t.TempDir()
	ca, cerPath, err := GenerateAndSaveCA(dir, nil, true)
	if err != nil {
		t.Fatalf("GenerateAndSaveCA failed: %v", err)
	}
	if cerPath == "" {
		t.Fatal("expected non-empty cerPath")
	}
	if !ca.cert.PermittedDNSDomainsCritical {
		t.Fatal("expected PermittedDNSDomainsCritical=true")
	}
	if !reflect.DeepEqual(ca.PermittedDomains(), DefaultAllowedDomains) {
		t.Fatalf("permitted domains mismatch: got=%v want=%v", ca.PermittedDomains(), DefaultAllowedDomains)
	}

	leaf, err := ca.CertForDomain("daily-cloudcode-pa.googleapis.com:443")
	if err != nil {
		t.Fatalf("CertForDomain failed for default domain: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{
		DNSName: "daily-cloudcode-pa.googleapis.com",
		Roots:   pool,
	}); err != nil {
		t.Fatalf("leaf verify failed for allowed domain: %v", err)
	}

	if _, err := ca.CertForDomain("example.com"); err == nil {
		t.Fatal("expected CertForDomain to reject unpermitted domain example.com")
	}
}

func TestCustomDomainsAndReload(t *testing.T) {
	dir := t.TempDir()
	custom := []string{"API.OPENAI.COM", "api.anthropic.com"}
	ca, _, err := GenerateAndSaveCA(dir, custom, true)
	if err != nil {
		t.Fatalf("GenerateAndSaveCA custom failed: %v", err)
	}

	for _, dom := range []string{"api.openai.com", "api.anthropic.com"} {
		leaf, err := ca.CertForDomain(dom)
		if err != nil {
			t.Fatalf("expected custom domain %s allowed, got err=%v", dom, err)
		}
		pool := x509.NewCertPool()
		pool.AddCert(ca.cert)
		if _, err := leaf.Leaf.Verify(x509.VerifyOptions{
			DNSName: dom,
			Roots:   pool,
		}); err != nil {
			t.Fatalf("custom domain %s cert verify failed: %v", dom, err)
		}
	}

	if _, err := ca.CertForDomain("example.com"); err == nil {
		t.Fatal("expected example.com to be rejected")
	}
	if _, err := ca.CertForDomain("accounts.google.com"); err == nil {
		t.Fatal("expected accounts.google.com to be rejected")
	}

	reloaded, err := LoadCA(dir)
	if err != nil {
		t.Fatalf("LoadCA failed: %v", err)
	}
	want := []string{"api.openai.com", "api.anthropic.com"}
	if !reflect.DeepEqual(reloaded.PermittedDomains(), want) {
		t.Fatalf("reloaded PermittedDomains mismatch: got=%v want=%v", reloaded.PermittedDomains(), want)
	}
	if !reloaded.AllowsDomain("api.openai.com") || reloaded.AllowsDomain("example.com") {
		t.Fatal("reloaded CA domain allowlist check failed")
	}
}

func TestNormalizeDomainsFiltersInvalid(t *testing.T) {
	in := []string{
		"",
		"  ",
		"*.openai.com",
		"api.openai.com/v1",
		"api.openai.com:443",
		"127.0.0.1",
		"2001:db8::1",
		"bad domain.com",
		"API.OpenAI.com",
		"api.openai.com",
		"  api.anthropic.com  ",
	}
	got := NormalizeDomains(in)
	want := []string{"api.openai.com", "api.anthropic.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeDomains got=%v want=%v", got, want)
	}

	fallback := NormalizeDomains([]string{"", "*.bad", "192.0.2.1"})
	if !reflect.DeepEqual(fallback, DefaultAllowedDomains) {
		t.Fatalf("NormalizeDomains fallback got=%v want=%v", fallback, DefaultAllowedDomains)
	}
}
