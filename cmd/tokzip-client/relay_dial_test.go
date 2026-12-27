package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/socks5"
)

func relayTestListener(test *testing.T) net.Listener {
	test.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestRelaySOCKS5Fallback(test *testing.T) {
	for _, sample := range []struct {
		name                        string
		reset, enabled, badPin      bool
		wantProxy, wantHTTP, wantOK bool
		http1, disconnect           bool
	}{
		{name: "reset before TLS", reset: true, enabled: true, wantProxy: true, wantHTTP: true, wantOK: true},
		{name: "opt in required", reset: true},
		{name: "pin mismatch on direct", enabled: true, badPin: true},
		{name: "pin mismatch on fallback", reset: true, enabled: true, badPin: true, wantProxy: true},
		{name: "HTTP failure never retried", enabled: true, wantHTTP: true, wantOK: true},
		{name: "disconnect after submission", enabled: true, wantHTTP: true, disconnect: true},
		{name: "HTTP2 disabled", enabled: true, reset: true, http1: true, wantHTTP: true, wantProxy: true, wantOK: true},
	} {
		test.Run(sample.name, func(test *testing.T) {
			protocol := 2
			if sample.http1 {
				test.Setenv("GODEBUG", "http2client=0")
				protocol = 1
			}
			var requests atomic.Int64
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				body, err := io.ReadAll(request.Body)
				if err != nil || string(body) != "one-frame" || request.ProtoMajor != protocol {
					test.Errorf("unexpected upload: bytes=%d, protocol=%s, err=%v", len(body), request.Proto, err)
				}
				if sample.disconnect {
					panic(http.ErrAbortHandler)
				}
				writer.WriteHeader(http.StatusBadGateway)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			target := server.Listener.Addr().String()
			if sample.reset {
				broken := relayTestListener(test)
				target = broken.Addr().String()
				go func() {
					if conn, err := broken.Accept(); err == nil {
						_ = conn.Close()
					}
				}()
			}
			proxy := relayTestListener(test)
			var proxied atomic.Bool
			go func() {
				client, err := proxy.Accept()
				if err != nil {
					return
				}
				defer client.Close()
				reader := bufio.NewReader(client)
				host, port, isSOCKS, err := socks5.AcceptClientProxy(client, reader)
				if err != nil || !isSOCKS || fmt.Sprintf("%s:%d", host, port) != target {
					return
				}
				proxied.Store(true)
				upstream, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() { _, _ = io.Copy(upstream, reader) }()
				_, _ = io.Copy(client, upstream)
			}()
			pin := fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
			if sample.badPin {
				pin = strings.Repeat("0", 64)
			}
			profile := RelayProfile{Name: "test", RelayURL: "https://" + target + "/v1/relay", RelayCertSHA256: pin,
				DirectRelay: true, SOCKS5Fallback: sample.enabled}
			override := filepath.Join(test.TempDir(), "mode.override")
			if err := os.WriteFile(override, []byte("metered"), 0o600); err != nil {
				test.Fatal(err)
			}
			app := NewClientApp(Config{Relays: []RelayProfile{profile}, UpstreamSOCKS5: proxy.Addr().String(), OverridePath: override}, nil)
			client := app.defaultRelay.nextFastClient()
			defer app.closeIdleConnections()
			ctx, cancel := context.WithTimeout(test.Context(), 5*time.Second)
			defer cancel()
			response, _, err := submitFrame(ctx, client, profile, []byte("one-frame"), "frame-id")
			if response != nil {
				response.Body.Close()
			}
			if (err == nil) != sample.wantOK || (response != nil && response.StatusCode != http.StatusBadGateway) {
				test.Fatalf("unexpected response: %v, err=%v", response, err)
			}
			if proxied.Load() != sample.wantProxy || (requests.Load() == 1) != sample.wantHTTP || requests.Load() > 1 {
				test.Fatalf("proxied=%t, submissions=%d", proxied.Load(), requests.Load())
			}
			stats := app.statsSnapshot(0)
			if stats["relay_fallback_enabled"] != sample.enabled || stats["relay_fallback_active"] != (sample.wantProxy && sample.wantOK) {
				test.Fatalf("unexpected fallback status: enabled=%v, active=%v", stats["relay_fallback_enabled"], stats["relay_fallback_active"])
			}
		})
	}
}

func TestRelayFallbackConfig(test *testing.T) {
	path := filepath.Join(test.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"relays":[{"relay_url":"http://relay.test/","direct_relay":true,"socks5_fallback":true}]}`), 0o600); err != nil {
		test.Fatal(err)
	}
	if _, err := readConfig(path, false); err == nil {
		test.Fatal("accepted non-TLS fallback relay")
	}
	profile := RelayProfile{DirectRelay: true, SOCKS5Fallback: true}
	for _, upstream := range []string{"", "direct"} {
		if profile.allowsFallback(upstream) {
			test.Fatal("enabled fallback without an upstream")
		}
	}
}

func TestRelayDirectDialCooldown(test *testing.T) {
	oldTimeout := relayDirectDialTimeout
	oldCooldown := relayDirectFallbackCooldown
	relayDirectDialTimeout = 200 * time.Millisecond
	relayDirectFallbackCooldown = 350 * time.Millisecond
	test.Cleanup(func() {
		relayDirectDialTimeout = oldTimeout
		relayDirectFallbackCooldown = oldCooldown
	})

	var requests atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	// Broken direct endpoint simulates a firewall stalling/dropping packets until timeout.
	broken := relayTestListener(test)
	var directHits atomic.Int64
	var directHang atomic.Bool
	directHang.Store(true)
	go func() {
		for {
			conn, err := broken.Accept()
			if err != nil {
				return
			}
			directHits.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				if directHang.Load() {
					time.Sleep(400 * time.Millisecond)
				}
			}(conn)
		}
	}()

	proxy := relayTestListener(test)
	var proxyHits atomic.Int64
	var proxyReject atomic.Bool
	go func() {
		for {
			client, err := proxy.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if proxyReject.Load() {
					return
				}
				reader := bufio.NewReader(c)
				host, port, isSOCKS, err := socks5.AcceptClientProxy(c, reader)
				if err != nil || !isSOCKS || fmt.Sprintf("%s:%d", host, port) != broken.Addr().String() {
					return
				}
				proxyHits.Add(1)
				upstream, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() { _, _ = io.Copy(upstream, reader) }()
				_, _ = io.Copy(c, upstream)
			}(client)
		}
	}()

	pin := fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
	profile := RelayProfile{
		Name:            "cooldown-test",
		RelayURL:        "https://" + broken.Addr().String() + "/v1/relay",
		RelayCertSHA256: pin,
		DirectRelay:     true,
		SOCKS5Fallback:  true,
	}
	override := filepath.Join(test.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("broadband-dedup"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(Config{
		Relays:         []RelayProfile{profile},
		UpstreamSOCKS5: proxy.Addr().String(),
		OverridePath:   override,
	}, nil)
	defer app.closeIdleConnections()

	doGet := func() (int, time.Duration, error) {
		ctx, cancel := context.WithTimeout(test.Context(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+broken.Addr().String()+"/healthz", nil)
		if err != nil {
			return 0, 0, err
		}
		t0 := time.Now()
		resp, err := app.defaultRelay.nextFastClient().Do(req)
		elapsed := time.Since(t0)
		if err != nil {
			return 0, elapsed, err
		}
		resp.Body.Close()
		return resp.StatusCode, elapsed, nil
	}

	// 1. First request stalls on direct timeout, then succeeds via SOCKS5 and opens cooldown.
	code, _, err := doGet()
	if err != nil || code != http.StatusOK {
		test.Fatalf("req1 failed: code=%d err=%v", code, err)
	}
	if directHits.Load() != 1 || proxyHits.Load() != 1 || !app.defaultRelay.inDirectCooldown(time.Now()) {
		test.Fatalf("req1 unexpected state: direct=%d proxy=%d cooldown=%t", directHits.Load(), proxyHits.Load(), app.defaultRelay.inDirectCooldown(time.Now()))
	}

	// 2. Flushing only transport idle conns keeps cooldown: next dial skips direct completely and is fast.
	app.defaultRelay.closeIdleConnections()
	code, elapsed2, err := doGet()
	if err != nil || code != http.StatusOK {
		test.Fatalf("req2 failed: code=%d err=%v", code, err)
	}
	if directHits.Load() != 1 || proxyHits.Load() != 2 || elapsed2 >= relayDirectDialTimeout {
		test.Fatalf("req2 should skip direct: direct=%d proxy=%d elapsed=%v", directHits.Load(), proxyHits.Load(), elapsed2)
	}

	// 3. Clearing cooldown re-probes direct.
	app.defaultRelay.clearDirectCooldown()
	app.defaultRelay.closeIdleConnections()
	code, _, err = doGet()
	if err != nil || code != http.StatusOK {
		test.Fatalf("req3 failed: code=%d err=%v", code, err)
	}
	if directHits.Load() != 2 || proxyHits.Load() != 3 {
		test.Fatalf("req3 should re-probe direct: direct=%d proxy=%d", directHits.Load(), proxyHits.Load())
	}

	// 4. Waiting past cooldown also re-probes direct.
	time.Sleep(relayDirectFallbackCooldown + 40*time.Millisecond)
	app.defaultRelay.closeIdleConnections()
	code, _, err = doGet()
	if err != nil || code != http.StatusOK {
		test.Fatalf("req4 failed: code=%d err=%v", code, err)
	}
	if directHits.Load() != 3 || proxyHits.Load() != 4 {
		test.Fatalf("req4 after expiry should re-probe direct: direct=%d proxy=%d", directHits.Load(), proxyHits.Load())
	}

	// 5. During cooldown, if SOCKS5 fails, cooldown is cleared and direct is attempted once.
	if !app.defaultRelay.inDirectCooldown(time.Now()) {
		test.Fatal("expected cooldown active before req5")
	}
	proxyReject.Store(true)
	app.defaultRelay.closeIdleConnections()
	if _, _, err := doGet(); err == nil {
		test.Fatal("expected req5 failure when both SOCKS5 and direct fail")
	}
	if directHits.Load() != 4 || app.defaultRelay.inDirectCooldown(time.Now()) {
		test.Fatalf("req5 should clear cooldown and try direct: direct=%d cooldown=%t", directHits.Load(), app.defaultRelay.inDirectCooldown(time.Now()))
	}
	proxyReject.Store(false)

	// 6. Pin mismatch on direct MUST NOT set cooldown or fall back to SOCKS5.
	badProfile := RelayProfile{
		Name:            "bad-pin-test",
		RelayURL:        "https://" + server.Listener.Addr().String() + "/v1/relay",
		RelayCertSHA256: strings.Repeat("0", 64),
		DirectRelay:     true,
		SOCKS5Fallback:  true,
	}
	badApp := NewClientApp(Config{
		Relays:         []RelayProfile{badProfile},
		UpstreamSOCKS5: proxy.Addr().String(),
		OverridePath:   override,
	}, nil)
	defer badApp.closeIdleConnections()
	req, _ := http.NewRequestWithContext(test.Context(), http.MethodGet, "https://"+server.Listener.Addr().String()+"/healthz", nil)
	if _, err := badApp.defaultRelay.nextFastClient().Do(req); err == nil {
		test.Fatal("expected pin mismatch error")
	}
	if badApp.defaultRelay.inDirectCooldown(time.Now()) || proxyHits.Load() != 4 {
		test.Fatalf("pin mismatch must not trigger cooldown or fallback: cooldown=%t proxy=%d", badApp.defaultRelay.inDirectCooldown(time.Now()), proxyHits.Load())
	}
}
