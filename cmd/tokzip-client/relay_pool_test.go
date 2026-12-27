package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/protocol"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

func TestRelayPoolConfigDefaultsAndClamping(t *testing.T) {
	cases := []struct {
		name           string
		rawJSON        string
		wantFast       int
		wantBulk       int
		wantDirectPool int
	}{
		{
			name:           "defaults when omitted",
			rawJSON:        `{"relay_url":"https://relay.test/v1/relay"}`,
			wantFast:       DefaultRelayFastConns,
			wantBulk:       DefaultRelayBulkConns,
			wantDirectPool: DefaultRelayFastConns,
		},
		{
			name:           "defaults when zero or negative",
			rawJSON:        `{"relay_url":"https://relay.test/v1/relay","relay_fast_conns":-3,"relay_bulk_conns":0}`,
			wantFast:       DefaultRelayFastConns,
			wantBulk:       DefaultRelayBulkConns,
			wantDirectPool: DefaultRelayFastConns,
		},
		{
			name:           "custom in-range values",
			rawJSON:        `{"relay_url":"https://relay.test/v1/relay","relay_fast_conns":6,"relay_bulk_conns":3}`,
			wantFast:       6,
			wantBulk:       3,
			wantDirectPool: 6,
		},
		{
			name:           "minimum single shard",
			rawJSON:        `{"relay_url":"https://relay.test/v1/relay","relay_fast_conns":1,"relay_bulk_conns":1}`,
			wantFast:       1,
			wantBulk:       1,
			wantDirectPool: 1,
		},
		{
			name:           "production 16/12 stays unclamped",
			rawJSON:        `{"relay_url":"https://relay.test/v1/relay","relay_fast_conns":16,"relay_bulk_conns":12}`,
			wantFast:       16,
			wantBulk:       12,
			wantDirectPool: 16,
		},
		{
			name:           "clamped to max",
			rawJSON:        `{"relay_url":"https://relay.test/v1/relay","relay_fast_conns":99,"relay_bulk_conns":80}`,
			wantFast:       MaxRelayPoolConns,
			wantBulk:       MaxRelayPoolConns,
			wantDirectPool: MaxRelayPoolConns,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.json")
			if err := os.WriteFile(cfgPath, []byte(tc.rawJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := readConfig(cfgPath, false)
			if err != nil {
				t.Fatalf("readConfig failed: %v", err)
			}
			cfg.OverridePath = filepath.Join(dir, "mode.override")
			if err := os.WriteFile(cfg.OverridePath, []byte("metered"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.UpstreamSOCKS5 = "direct"

			app := NewClientApp(cfg, nil)
			defer app.closeIdleConnections()

			if app.cfg.RelayFastConns != tc.wantFast || app.cfg.RelayBulkConns != tc.wantBulk {
				t.Fatalf("normalized config fast=%d bulk=%d, want %d/%d",
					app.cfg.RelayFastConns, app.cfg.RelayBulkConns, tc.wantFast, tc.wantBulk)
			}
			if app.defaultRelay == nil {
				t.Fatal("defaultRelay is nil")
			}
			if len(app.defaultRelay.fastClients) != tc.wantFast {
				t.Fatalf("len(fastClients)=%d, want %d", len(app.defaultRelay.fastClients), tc.wantFast)
			}
			if len(app.defaultRelay.bulkClients) != tc.wantBulk {
				t.Fatalf("len(bulkClients)=%d, want %d", len(app.defaultRelay.bulkClients), tc.wantBulk)
			}
			if len(app.directClients) != tc.wantDirectPool {
				t.Fatalf("len(directClients)=%d, want %d", len(app.directClients), tc.wantDirectPool)
			}

			// Verify every shard has its own independent http.Client and http.Transport instance.
			seenClients := make(map[*http.Client]struct{})
			seenTransports := make(map[http.RoundTripper]struct{})
			allClients := make([]*http.Client, 0, tc.wantFast+tc.wantBulk+tc.wantDirectPool)
			allClients = append(allClients, app.defaultRelay.fastClients...)
			allClients = append(allClients, app.defaultRelay.bulkClients...)
			allClients = append(allClients, app.directClients...)
			for _, c := range allClients {
				if c == nil || c.Transport == nil {
					t.Fatal("nil client or transport in pool")
				}
				if _, dup := seenClients[c]; dup {
					t.Fatal("duplicate *http.Client shared across shards")
				}
				seenClients[c] = struct{}{}
				if _, dup := seenTransports[c.Transport]; dup {
					t.Fatal("duplicate *http.Transport shared across shards")
				}
				seenTransports[c.Transport] = struct{}{}
			}

			// Verify statsSnapshot reports resolved pool sizes.
			stats := app.statsSnapshot(0)
			if stats["relay_fast_conns"] != tc.wantFast || stats["relay_bulk_conns"] != tc.wantBulk {
				t.Fatalf("stats pool sizes fast=%v bulk=%v, want %d/%d",
					stats["relay_fast_conns"], stats["relay_bulk_conns"], tc.wantFast, tc.wantBulk)
			}

			// Verify deterministic round-robin order on fast and bulk pools.
			for i := 0; i < tc.wantFast*2; i++ {
				got := app.defaultRelay.nextFastClient()
				want := app.defaultRelay.fastClients[i%tc.wantFast]
				if got != want {
					t.Fatalf("fast RR step %d: got shard %p, want %p", i, got, want)
				}
			}
			for i := 0; i < tc.wantBulk*2; i++ {
				got := app.defaultRelay.nextBulkClient()
				want := app.defaultRelay.bulkClients[i%tc.wantBulk]
				if got != want {
					t.Fatalf("bulk RR step %d: got shard %p, want %p", i, got, want)
				}
			}
		})
	}

	// Nil / empty defensive checks.
	var nilRelay *relayRuntime
	if nilRelay.nextFastClient() != nil || nilRelay.nextBulkClient() != nil {
		t.Fatal("nil relay returned non-nil client")
	}
	nilRelay.closeIdleConnections()
	emptyRelay := &relayRuntime{}
	if emptyRelay.nextFastClient() != nil || emptyRelay.nextBulkClient() != nil {
		t.Fatal("empty relay returned non-nil client")
	}
	var nilApp *ClientApp
	if nilApp.nextDirectClient() != nil {
		t.Fatal("nil app returned non-nil direct client")
	}
	nilApp.closeIdleConnections()
}

func TestRelayPoolRoundRobinDistinctTCPConnections(t *testing.T) {
	var (
		mu          sync.Mutex
		addrCounts  = make(map[string]int)
		phaseGate   chan struct{}
		arrived     atomic.Int64
		targetCount int64
	)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		addrCounts[r.RemoteAddr]++
		gate := phaseGate
		want := targetCount
		mu.Unlock()

		if gate != nil {
			if arrived.Add(1) == want {
				close(gate)
			}
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	pin := fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
	override := filepath.Join(t.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("metered"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:    override,
		UpstreamSOCKS5:  "direct",
		DirectRelay:     true,
		RelayURL:        server.URL + "/v1/relay",
		RelayPSK:        "pool-test-psk",
		RelayCertSHA256: pin,
	}, nil)
	defer app.closeIdleConnections()

	relay := app.defaultRelay
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	makePrep := func(body []byte) *protocol.PreparedPayload {
		t.Helper()
		prep, err := protocol.PreparePayload(protocol.RelayMeta{
			Method:  http.MethodPost,
			Target:  "https://origin.test/v1/responses",
			Headers: http.Header{"Content-Type": {"application/json"}},
		}, body, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return prep
	}

	// 1. Warm up all 4 fast shards sequentially so each opens its persistent H2 TCP connection.
	for i := range DefaultRelayFastConns {
		prep := makePrep([]byte(fmt.Sprintf(`{"fast_warmup":%d}`, i)))
		res, err := postRelayWithHeal(ctx, relay, prep)
		if err != nil {
			t.Fatalf("fast warmup %d failed: %v", i, err)
		}
		_ = res.response.Body.Close()
		if res.lane != "fast" {
			t.Fatalf("fast warmup %d lane=%q, want fast", i, res.lane)
		}
	}

	mu.Lock()
	fastWarmAddrs := make(map[string]int, len(addrCounts))
	for k, v := range addrCounts {
		fastWarmAddrs[k] = v
	}
	addrCounts = make(map[string]int)
	mu.Unlock()

	if len(fastWarmAddrs) != DefaultRelayFastConns {
		t.Fatalf("fast warmup used %d distinct TCP connections (%v), want %d", len(fastWarmAddrs), fastWarmAddrs, DefaultRelayFastConns)
	}

	// 2. Fire 16 concurrent fast-lane requests held together at a barrier.
	const fastBurst = 16
	mu.Lock()
	phaseGate = make(chan struct{})
	targetCount = fastBurst
	arrived.Store(0)
	mu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, fastBurst)
	for i := range fastBurst {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			prep := makePrep([]byte(fmt.Sprintf(`{"fast_burst":%d}`, idx)))
			res, err := postRelayWithHeal(ctx, relay, prep)
			if err != nil {
				errCh <- fmt.Errorf("fast burst %d: %w", idx, err)
				return
			}
			_, _ = io.Copy(io.Discard, res.response.Body)
			_ = res.response.Body.Close()
			if res.lane != "fast" {
				errCh <- fmt.Errorf("fast burst %d lane=%q", idx, res.lane)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	fastBurstAddrs := addrCounts
	addrCounts = make(map[string]int)
	phaseGate = nil
	mu.Unlock()

	if len(fastBurstAddrs) != DefaultRelayFastConns {
		t.Fatalf("fast burst used %d distinct TCP connections (%v), want %d", len(fastBurstAddrs), fastBurstAddrs, DefaultRelayFastConns)
	}
	for addr, count := range fastBurstAddrs {
		if _, known := fastWarmAddrs[addr]; !known {
			t.Fatalf("fast burst opened unexpected connection %s (warm=%v)", addr, fastWarmAddrs)
		}
		if count != fastBurst/DefaultRelayFastConns {
			t.Fatalf("fast shard %s handled %d requests, want %d (all=%v)", addr, count, fastBurst/DefaultRelayFastConns, fastBurstAddrs)
		}
	}

	// 3. Warm up both bulk shards with unique >32KB incompressible payloads.
	makeBulkPrep := func(seed byte) *protocol.PreparedPayload {
		t.Helper()
		payload := make([]byte, 48*1024)
		var key [32]byte
		key[0] = seed
		if _, err := rand.NewChaCha8(key).Read(payload); err != nil {
			t.Fatal(err)
		}
		return makePrep(payload)
	}

	for i := range DefaultRelayBulkConns {
		res, err := postRelayWithHeal(ctx, relay, makeBulkPrep(byte(10+i)))
		if err != nil {
			t.Fatalf("bulk warmup %d failed: %v", i, err)
		}
		_ = res.response.Body.Close()
		if res.lane != "bulk" {
			t.Fatalf("bulk warmup %d lane=%q, want bulk", i, res.lane)
		}
	}

	mu.Lock()
	bulkWarmAddrs := make(map[string]int, len(addrCounts))
	for k, v := range addrCounts {
		bulkWarmAddrs[k] = v
	}
	addrCounts = make(map[string]int)
	mu.Unlock()

	if len(bulkWarmAddrs) != DefaultRelayBulkConns {
		t.Fatalf("bulk warmup used %d distinct TCP connections (%v), want %d", len(bulkWarmAddrs), bulkWarmAddrs, DefaultRelayBulkConns)
	}
	for addr := range bulkWarmAddrs {
		if _, overlap := fastWarmAddrs[addr]; overlap {
			t.Fatalf("bulk shard reused fast shard TCP connection %s", addr)
		}
	}

	// 4. Fire 6 concurrent bulk-lane requests held together at a barrier.
	const bulkBurst = 6
	mu.Lock()
	phaseGate = make(chan struct{})
	targetCount = bulkBurst
	arrived.Store(0)
	mu.Unlock()

	bulkErrCh := make(chan error, bulkBurst)
	for i := range bulkBurst {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := postRelayWithHeal(ctx, relay, makeBulkPrep(byte(50+idx)))
			if err != nil {
				bulkErrCh <- fmt.Errorf("bulk burst %d: %w", idx, err)
				return
			}
			_, _ = io.Copy(io.Discard, res.response.Body)
			_ = res.response.Body.Close()
			if res.lane != "bulk" {
				bulkErrCh <- fmt.Errorf("bulk burst %d lane=%q", idx, res.lane)
			}
		}(i)
	}
	wg.Wait()
	close(bulkErrCh)
	for err := range bulkErrCh {
		t.Fatal(err)
	}

	mu.Lock()
	bulkBurstAddrs := addrCounts
	phaseGate = nil
	mu.Unlock()

	if len(bulkBurstAddrs) != DefaultRelayBulkConns {
		t.Fatalf("bulk burst used %d distinct TCP connections (%v), want %d", len(bulkBurstAddrs), bulkBurstAddrs, DefaultRelayBulkConns)
	}
	for addr, count := range bulkBurstAddrs {
		if _, known := bulkWarmAddrs[addr]; !known {
			t.Fatalf("bulk burst opened unexpected connection %s (warm=%v)", addr, bulkWarmAddrs)
		}
		if count != bulkBurst/DefaultRelayBulkConns {
			t.Fatalf("bulk shard %s handled %d requests, want %d (all=%v)", addr, count, bulkBurst/DefaultRelayBulkConns, bulkBurstAddrs)
		}
	}
}

func TestDirectPoolRoundRobinDistinctTCPConnections(t *testing.T) {
	var (
		mu         sync.Mutex
		addrCounts = make(map[string]int)
	)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2 on direct pool, got %s", r.Proto)
		}
		mu.Lock()
		addrCounts[r.RemoteAddr]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "direct-ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	override := filepath.Join(t.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("bypass"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:   override,
		UpstreamSOCKS5: "direct",
		RelayFastConns: 4,
	}, nil)
	defer app.closeIdleConnections()

	// Trust the test TLS cert on each independent direct shard while keeping separate transports.
	certPool := server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	for _, client := range app.directClients {
		tr := client.Transport.(*http.Transport)
		tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		tr.TLSClientConfig.RootCAs = certPool
	}

	targetHost := strings.TrimPrefix(server.URL, "https://")
	// Warm up all 4 independent direct shards, then run 8 concurrent requests across them.
	for i := range 4 {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"warm":%d}`, i)))
		rec := httptest.NewRecorder()
		app.handleInterceptedHTTP(rec, req, targetHost)
		if rec.Code != http.StatusOK {
			t.Fatalf("direct warmup %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"i":%d}`, idx)))
			rec := httptest.NewRecorder()
			app.handleInterceptedHTTP(rec, req, targetHost)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("direct request %d status=%d body=%s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(addrCounts) != 4 {
		t.Fatalf("direct pool used %d distinct TCP connections (%v), want 4", len(addrCounts), addrCounts)
	}
	for addr, count := range addrCounts {
		if count != 3 {
			t.Fatalf("direct shard %s handled %d requests, want 3 (all=%v)", addr, count, addrCounts)
		}
	}
}

func TestRelayPoolMultiShardFallbackAndPinnedCert(t *testing.T) {
	var (
		mu         sync.Mutex
		addrCounts = make(map[string]int)
	)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2 over SOCKS5 fallback, got %s", r.Proto)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		addrCounts[r.RemoteAddr]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	// Broken direct endpoint that immediately closes every TCP connection.
	broken := relayTestListener(t)
	go func() {
		for {
			conn, err := broken.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	// Looping SOCKS5 proxy that forwards connections to the real TLS HTTP/2 server.
	proxy := relayTestListener(t)
	var proxiedConns atomic.Int64
	go func() {
		for {
			client, err := proxy.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				reader := bufio.NewReader(c)
				host, port, isSOCKS, err := socks5.AcceptClientProxy(c, reader)
				if err != nil || !isSOCKS || fmt.Sprintf("%s:%d", host, port) != broken.Addr().String() {
					return
				}
				proxiedConns.Add(1)
				upstream, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 2*time.Second)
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
	override := filepath.Join(t.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("metered"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := RelayProfile{
		Name:            "fallback-pool",
		RelayURL:        "https://" + broken.Addr().String() + "/v1/relay",
		RelayPSK:        "fallback-psk",
		RelayCertSHA256: pin,
		DirectRelay:     true,
		SOCKS5Fallback:  true,
	}
	app := NewClientApp(Config{
		Relays:         []RelayProfile{profile},
		UpstreamSOCKS5: proxy.Addr().String(),
		OverridePath:   override,
		RelayFastConns: 4,
		RelayBulkConns: 2,
	}, nil)
	defer app.closeIdleConnections()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Warm each shard sequentially through fallback, then send a concurrent round.
	for i := range 4 {
		resp, _, err := submitFrame(ctx, app.defaultRelay.nextFastClient(), profile, []byte("warmup"), fmt.Sprintf("w-%d", i))
		if err != nil {
			t.Fatalf("fallback warmup %d failed: %v", i, err)
		}
		_ = resp.Body.Close()
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, _, err := submitFrame(ctx, app.defaultRelay.nextFastClient(), profile, []byte("burst"), fmt.Sprintf("b-%d", idx))
			if err != nil {
				errCh <- fmt.Errorf("fallback burst %d: %w", idx, err)
				return
			}
			_ = resp.Body.Close()
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if !app.defaultRelay.viaFallback.Load() {
		t.Fatal("expected relay.viaFallback=true after fallback dials")
	}
	if proxiedConns.Load() != 4 {
		t.Fatalf("expected 4 distinct SOCKS5 fallback tunnels, got %d", proxiedConns.Load())
	}
	mu.Lock()
	if len(addrCounts) != 4 {
		t.Fatalf("expected 4 distinct server TCP connections across shards, got %d (%v)", len(addrCounts), addrCounts)
	}
	mu.Unlock()

	// Verify bad cert pin is rejected across ALL shards without falling back.
	badProfile := profile
	badProfile.RelayURL = server.URL + "/v1/relay"
	badProfile.RelayCertSHA256 = strings.Repeat("0", 64)
	beforeProxy := proxiedConns.Load()
	badApp := NewClientApp(Config{
		Relays:         []RelayProfile{badProfile},
		UpstreamSOCKS5: proxy.Addr().String(),
		OverridePath:   override,
		RelayFastConns: 4,
	}, nil)
	defer badApp.closeIdleConnections()
	for i := range 4 {
		resp, _, err := submitFrame(ctx, badApp.defaultRelay.nextFastClient(), badProfile, []byte("pin-check"), fmt.Sprintf("p-%d", i))
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("shard %d accepted mismatched cert pin", i)
		}
	}
	if proxiedConns.Load() != beforeProxy {
		t.Fatal("pinned cert mismatch fell back to SOCKS5")
	}
}

func TestRelayPoolHealthCheckAcrossShards(t *testing.T) {
	var (
		mu         sync.Mutex
		addrCounts = make(map[string]int)
	)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Relay-Auth") != "hz-psk" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		addrCounts[r.RemoteAddr]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":           true,
			"reqs":         42,
			"cache_chunks": 12,
			"cache_bytes":  65536,
		})
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	pin := fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
	override := filepath.Join(t.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("metered"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:    override,
		UpstreamSOCKS5:  "direct",
		DirectRelay:     true,
		RelayURL:        server.URL + "/v1/relay",
		RelayPSK:        "hz-psk",
		RelayCertSHA256: pin,
		RelayFastConns:  4,
	}, nil)
	defer app.closeIdleConnections()

	// Sequential warmup + concurrent health probes rotate across all 4 fast shards.
	for i := range 4 {
		res := app.relayHealth(t.Context())
		if len(res.Relays) != 1 || !res.Relays[0].OK || res.Relays[0].Reqs != 42 {
			t.Fatalf("health probe %d failed: %+v", i, res)
		}
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res := app.relayHealth(t.Context())
			if len(res.Relays) != 1 || !res.Relays[0].OK {
				errCh <- fmt.Errorf("concurrent probe %d: %+v", idx, res)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	if len(addrCounts) != 4 {
		t.Fatalf("health probes used %d distinct TCP connections (%v), want 4", len(addrCounts), addrCounts)
	}
	mu.Unlock()

	// Uninitialized fastClients returns clean error.
	uninit := &relayRuntime{profile: RelayProfile{Name: "empty", RelayURL: server.URL + "/v1/relay"}}
	item := app.probeOneRelayHealth(t.Context(), 0, uninit)
	if item.OK || item.Error != "relay client not initialized" {
		t.Fatalf("uninitialized relay health = %+v, want error", item)
	}
}

func TestRelayPoolConcurrentSSEStreams(t *testing.T) {
	const streams = 20
	var (
		mu         sync.Mutex
		addrCounts = make(map[string]int)
		active     atomic.Int64
		peakActive atomic.Int64
	)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			prev := peakActive.Load()
			if cur <= prev || peakActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		addrCounts[r.RemoteAddr]++
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Relay-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		gz := gzip.NewWriter(w)
		for chunk := 1; chunk <= 3; chunk++ {
			_, _ = fmt.Fprintf(gz, "data: {\"chunk\":%d}\n\n", chunk)
			_ = gz.Flush()
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
		_ = gz.Close()
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	pin := fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
	override := filepath.Join(t.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("satellite-lossless"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:    override,
		UpstreamSOCKS5:  "direct",
		DirectRelay:     true,
		RelayURL:        server.URL + "/v1/relay",
		RelayPSK:        "sse-psk",
		RelayCertSHA256: pin,
		RelayFastConns:  4,
	}, nil)
	defer app.closeIdleConnections()

	// Warm up all 4 shards so H2 connections exist before launching the 20-stream burst.
	for i := range 4 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(fmt.Sprintf(`{"warm":%d}`, i))))
		app.handleInterceptedHTTP(rec, req, "origin.test")
		if rec.Code != http.StatusOK {
			t.Fatalf("warmup %d status=%d", i, rec.Code)
		}
	}

	mu.Lock()
	addrCounts = make(map[string]int)
	mu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, streams)
	for i := range streams {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			payload := fmt.Sprintf(`{"stream":%d,"prompt":"%s"}`, idx, strings.Repeat("hello-tokzip ", 40))
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			app.handleInterceptedHTTP(rec, req, "origin.test")
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("stream %d status=%d body=%s", idx, rec.Code, rec.Body.String())
				return
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"chunk":1`) || !strings.Contains(body, `"chunk":3`) {
				errCh <- fmt.Errorf("stream %d incomplete SSE body: %q", idx, body)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(addrCounts) != 4 {
		t.Fatalf("20 concurrent SSE streams used %d TCP connections (%v), want 4", len(addrCounts), addrCounts)
	}
	for addr, count := range addrCounts {
		if count != streams/4 {
			t.Fatalf("shard %s served %d streams, want %d (all=%v)", addr, count, streams/4, addrCounts)
		}
	}
	if app.accelReqs.Load() != int64(streams+4) {
		t.Fatalf("accelReqs=%d, want %d", app.accelReqs.Load(), streams+4)
	}
	if peakActive.Load() < 8 {
		t.Fatalf("expected high concurrency across SSE streams, peakActive=%d", peakActive.Load())
	}
}
