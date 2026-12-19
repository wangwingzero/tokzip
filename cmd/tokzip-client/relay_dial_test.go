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
