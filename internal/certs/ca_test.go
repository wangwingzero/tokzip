package certs

import (
	"crypto/x509"
	"reflect"
	"testing"
)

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
