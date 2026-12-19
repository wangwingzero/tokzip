package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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

	"github.com/wangwingzero/tokzip/internal/certs"
	"github.com/wangwingzero/tokzip/internal/netdetect"
	"github.com/wangwingzero/tokzip/internal/protocol"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

func newTestPSK(t *testing.T) string {
	t.Helper()
	var pskRaw [32]byte
	if _, err := rand.Read(pskRaw[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(pskRaw[:])
}

func startMockSOCKS5(t *testing.T, reply string) (string, *atomic.Value) {
	t.Helper()
	var targetSeen atomic.Value
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				hdr := make([]byte, 2)
				if _, err := io.ReadFull(br, hdr); err != nil {
					return
				}
				methods := make([]byte, int(hdr[1]))
				_, _ = io.ReadFull(br, methods)
				_, _ = conn.Write([]byte{0x05, 0x00})
				req := make([]byte, 4)
				if _, err := io.ReadFull(br, req); err != nil {
					return
				}
				var host string
				switch req[3] {
				case 0x03:
					lb, _ := br.ReadByte()
					dom := make([]byte, int(lb))
					_, _ = io.ReadFull(br, dom)
					host = string(dom)
				case 0x01:
					ip := make([]byte, 4)
					_, _ = io.ReadFull(br, ip)
					host = net.IP(ip).String()
				}
				pb := make([]byte, 2)
				_, _ = io.ReadFull(br, pb)
				port := binary.BigEndian.Uint16(pb)
				targetSeen.Store(fmt.Sprintf("%s:%d", host, port))
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
				_, _ = io.WriteString(conn, reply)
			}(c)
		}
	}()
	return ln.Addr().String(), &targetSeen
}

func TestLoopbackRelayV2StreamingAndConcurrency(t *testing.T) {
	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, certs.DefaultAllowedDomains, true)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Mock upstream SSE server returning multiple streamed events
	var lastOriginBody atomic.Value
	originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastOriginBody.Store(string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := 1; i <= 3; i++ {
			_, _ = fmt.Fprintf(w, "data: {\"chunk\":%d,\"detail\":\"%s\"}\n\n", i, strings.Repeat("tokzip-sample-context-segment", 20))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
	}))
	defer originSrv.Close()

	// 2. Mock upstream SOCKS5 passthrough server
	mockSOCKSAddr, passthroughTargetSeen := startMockSOCKS5(t, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nPASS")

	// 3. Start v2 relay server with RecipeCache + Streaming Gzip
	psk := newTestPSK(t)
	relayCache := protocol.NewChunkCache(32*1024*1024, time.Hour)
	relayRecipes := protocol.NewRecipeCache(128, time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Auth") != psk {
			http.NotFound(w, r)
			return
		}
		frameBytes, _ := io.ReadAll(r.Body)
		meta, bodyBytes, mr, err := protocol.DecodeAndReconstructV2(frameBytes, relayCache, relayRecipes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if mr.BaseMissing || len(mr.Missing) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TokZip-Missing", "1")
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(mr)
			return
		}
		outReq, _ := http.NewRequestWithContext(r.Context(), meta.Method, originSrv.URL+"/v1internal:streamGenerateContent?alt=sse", bytes.NewReader(bodyBytes))
		resp, err := originSrv.Client().Do(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		useGz := strings.Contains(strings.ToLower(r.Header.Get("X-Relay-Accept-Encoding")), "gzip")
		if useGz {
			w.Header().Set("X-Relay-Encoding", "gzip")
		}
		w.WriteHeader(resp.StatusCode)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		var gz *gzip.Writer
		var dst io.Writer = w
		if useGz {
			gz, _ = gzip.NewWriterLevel(w, gzip.BestSpeed)
			dst = gz
		}
		buf := make([]byte, 1024)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = dst.Write(buf[:n])
				if gz != nil {
					_ = gz.Flush()
				}
				if fl != nil {
					fl.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
		if gz != nil {
			_ = gz.Close()
		}
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp := hex.EncodeToString(fpBytes[:])

	overrideFile := filepath.Join(tmp, "mode.override")
	if err := os.WriteFile(overrideFile, []byte("satellite\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	app := NewClientApp(Config{
		ListenAddr:       proxyAddr,
		AdminAddr:        adminAddr,
		UpstreamSOCKS5:   mockSOCKSAddr,
		RelayURL:         relaySrv.URL + "/v1/relay",
		RelayPSK:         psk,
		RelayCertSHA256:  fp,
		ImageSlimEnabled: true,
		DirectRelay:      true,
		OverridePath:     overrideFile,
	}, ca)
	app.directClients = []*http.Client{originSrv.Client()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.Run(ctx)
	}()
	time.Sleep(150 * time.Millisecond)

	caPool := caCertPool(t, filepath.Join(tmp, "ca.cer"))
	simClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socks5.Dial(ctx, proxyAddr, addr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: caPool},
			ForceAttemptHTTP2: true,
		},
	}

	largeText := strings.Repeat("tokzip-satellite-context-dedup-segment-", 6000)
	body1 := fmt.Sprintf(`{"model":"gemini-2.5-pro","request":{"contents":[{"role":"user","parts":[{"text":%q}]}]}}`, largeText)
	body2 := fmt.Sprintf(`{"model":"gemini-2.5-pro","request":{"contents":[{"role":"user","parts":[{"text":%q},{"text":"append step 2"}]}]}}`, largeText)

	// Turn 1
	resp1, err := simClient.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body1))
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	sse1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if strings.Count(string(sse1), "tokzip-sample-context-segment") < 3 {
		t.Fatalf("unexpected streaming gzip SSE1: %s", string(sse1))
	}

	// Turn 2 -> triggers Recipe Prefix Delta + Header Dedup + Fast Lane
	resp2, err := simClient.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body2))
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()

	// Turn 3 after BOTH server ChunkCache and RecipeCache wipe -> full multi-step 428 heal
	relayCache.Clear()
	relayRecipes.Clear()
	resp3, err := simClient.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body2))
	if err != nil {
		t.Fatalf("Turn 3 (full 428 heal) failed: %v", err)
	}
	_, _ = io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if got, _ := lastOriginBody.Load().(string); got != body2 {
		t.Fatalf("Turn 3 healed body mismatch")
	}

	// 20-goroutine concurrent stress across both Fast & Bulk lanes while clearing cache mid-flight
	var wg sync.WaitGroup
	var errCount atomic.Int64
	for g := 0; g < 20; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := body2
			if id%3 == 0 {
				payload = fmt.Sprintf(`{"model":"gemini-2.5-pro","request":{"contents":[{"role":"user","parts":[{"text":%q},{"text":"worker-%d"}]}]}}`, largeText, id)
			}
			if id == 10 {
				relayCache.Clear()
				relayRecipes.Clear()
			}
			req, _ := http.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := simClient.Do(req)
			if err != nil {
				errCount.Add(1)
				return
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				errCount.Add(1)
			}
		}(g)
	}
	wg.Wait()
	if errCount.Load() > 0 {
		t.Fatalf("concurrent race stress had %d failures", errCount.Load())
	}

	// Check /stats
	stResp, err := http.Get("http://" + adminAddr + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var stMap map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&stMap)
	stResp.Body.Close()
	t.Logf("Loopback v2 stats: accel=%v inf_saved=%.2f%% down_saved=%.2f%% recipe_delta=%v hdr_dedup=%v",
		stMap["accelerated_requests"], stMap["inference_saved_percent"], stMap["downlink_saved_percent"],
		stMap["recipe_delta_hits"], stMap["header_dedup_hits"])
	if stMap["recipe_delta_hits"].(float64) < 1 {
		t.Fatalf("expected recipe_delta_hits >= 1, got %v", stMap["recipe_delta_hits"])
	}
	if stMap["downlink_saved_percent"].(float64) < 50 {
		t.Fatalf("expected downlink gzip saved >= 50%%, got %v", stMap["downlink_saved_percent"])
	}

	// Verify non-allowlisted domain goes to mockSOCKS zero-decrypt passthrough (even when DirectRelay=true)
	ptConn, err := socks5.Dial(context.Background(), proxyAddr, "passthrough.example.test:80")
	if err != nil {
		t.Fatalf("passthrough dial failed: %v", err)
	}
	ptResp, _ := io.ReadAll(ptConn)
	ptConn.Close()
	if !strings.Contains(string(ptResp), "PASS") {
		t.Fatalf("expected passthrough echo PASS, got %q", string(ptResp))
	}
	if gotTarget, _ := passthroughTargetSeen.Load().(string); gotTarget != "passthrough.example.test:80" {
		t.Fatalf("expected passthrough target passthrough.example.test:80, got %v", gotTarget)
	}
}

func caCertPool(t *testing.T, cerPath string) *x509.CertPool {
	t.Helper()
	b, err := os.ReadFile(cerPath)
	if err != nil {
		t.Fatal(err)
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(b) {
		t.Fatal("failed to append CA PEM")
	}
	return p
}

func TestExtractV2RayProxyHost(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "hysteria_settings_address",
			raw:  `{"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"proxy","protocol":"hysteria","settings":{"address":"RELAY-SG.EXAMPLE.TEST","port":44301}}]}`,
			want: "relay-sg.example.test",
		},
		{
			name: "vless_vnext_address",
			raw:  `{"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"vnext":[{"address":"198.51.100.10","port":44302}]}}]}`,
			want: "198.51.100.10",
		},
		{
			name: "ss_servers_address",
			raw:  `{"outbounds":[{"tag":"proxy","protocol":"shadowsocks","settings":{"servers":[{"address":"198.51.100.20","port":44303}]}}]}`,
			want: "198.51.100.20",
		},
		{
			name: "singbox_server_field",
			raw:  `{"outbounds":[{"tag":"proxy","type":"vless","server":"relay-jp.example.test","server_port":44304}]}`,
			want: "relay-jp.example.test",
		},
		{
			name: "missing_proxy_tag",
			raw:  `{"outbounds":[{"tag":"direct","protocol":"freedom"}]}`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractV2RayProxyHost([]byte(tc.raw)); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestSelectRouteCoLocatedBroadband(t *testing.T) {
	app := NewClientApp(Config{
		Relays: []RelayProfile{
			{
				Name:           "relay-a",
				MatchHosts:     []string{"relay-sg.example.test"},
				RelayURL:       "https://relay.relay-sg.example.test:18443/v1/relay",
				BroadbandDedup: true,
			},
			{
				Name:           "relay-b",
				MatchHosts:     []string{"198.51.100.10"},
				RelayURL:       "https://198.51.100.10:18443/v1/relay",
				BroadbandDedup: true,
				Default:        true,
			},
		},
	}, nil)

	app.setActiveProxyHost("relay-sg.example.test")
	m, r := app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBypass, Override: "auto", InitialRTO: 1000, WlanCost: "Unrestricted"})
	if m != netdetect.ModeBroadbandDedup || r == nil || r.profile.Name != "relay-a" {
		t.Fatalf("expected broadband-dedup+relay-a, got mode=%s relay=%v", m, r)
	}

	app.setActiveProxyHost("198.51.100.10")
	m, r = app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBypass, Override: "auto", InitialRTO: 1000, WlanCost: "Unrestricted"})
	if m != netdetect.ModeBroadbandDedup || r == nil || r.profile.Name != "relay-b" {
		t.Fatalf("expected broadband-dedup+relay-b, got mode=%s relay=%v", m, r)
	}

	app.setActiveProxyHost("us.example.test")
	m, r = app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBypass, Override: "auto", InitialRTO: 1000, WlanCost: "Unrestricted"})
	if m != netdetect.ModeBypass || r != nil {
		t.Fatalf("expected bypass+nil for third-party host, got mode=%s relay=%v", m, r)
	}

	app.setActiveProxyHost("relay-sg.example.test")
	m, r = app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBypass, Override: "bypass"})
	if m != netdetect.ModeBypass || r != nil {
		t.Fatalf("expected explicit bypass override to force bypass, got mode=%s relay=%v", m, r)
	}

	app.setActiveProxyHost("other.inflight.example")
	m, r = app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeSatellite, Override: "auto", InitialRTO: 2000})
	if m != netdetect.ModeSatellite || r == nil || r.profile.Name != "relay-b" {
		t.Fatalf("expected satellite+relay-b default fallback, got mode=%s relay=%v", m, r)
	}
}

func autoBroadbandConfig(test *testing.T, args ...string) Config {
	test.Helper()
	root := test.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"auto_broadband":true}`), 0600); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mode.override"), []byte("bypass"), 0600); err != nil {
		test.Fatal(err)
	}
	flags := flag.NewFlagSet("tokzip-client", flag.ContinueOnError)
	paths := bindInstancePaths(flags)
	if err := flags.Parse(append([]string{"-data-dir", root}, args...)); err != nil {
		test.Fatal(err)
	}
	cfg, err := paths.loadConfig(flags, false)
	if err != nil {
		test.Fatal(err)
	}
	return cfg
}

func TestAutoBroadbandFlagAndStats(test *testing.T) {
	for _, sample := range []struct {
		name    string
		args    []string
		enabled bool
	}{
		{"enabled", []string{"-auto-broadband"}, true},
		{"default off despite config", nil, false},
		{"disabled", []string{"-auto-broadband=false"}, false},
	} {
		test.Run(sample.name, func(test *testing.T) {
			cfg := autoBroadbandConfig(test, sample.args...)
			cfg.Relays = []RelayProfile{{Name: "primary", Default: true, BroadbandDedup: true}}
			app := NewClientApp(cfg, nil)
			mode, relay := app.selectRoute(netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeBypass})
			if sample.enabled {
				if mode != netdetect.ModeBroadbandDedup || relay != app.relays[0] {
					test.Errorf("expected primary broadband route, got %s, %v", mode, relay)
				}
			} else if mode != netdetect.ModeBypass || relay != nil {
				test.Errorf("expected bypass, got %s, %v", mode, relay)
			}
			response := httptest.NewRecorder()
			app.handleStats(response, httptest.NewRequest(http.MethodGet, "/stats", nil))
			var stats map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &stats); err != nil {
				test.Fatal(err)
			}
			if stats["auto_broadband"] != sample.enabled || stats["effective_mode"] != "bypass" {
				test.Errorf("expected auto_broadband=%t during explicit bypass, got %v, %v", sample.enabled, stats["auto_broadband"], stats["effective_mode"])
			}
		})
	}
}

func TestAutoBroadbandRoutePriority(test *testing.T) {
	cfg := autoBroadbandConfig(test, "-auto-broadband")
	cfg.Relays = []RelayProfile{
		{Name: "local", MatchHosts: []string{"local.test"}, BroadbandDedup: true},
		{Name: "disabled", MatchHosts: []string{"disabled.test"}},
		{Name: "primary", Default: true, BroadbandDedup: true},
	}
	app := NewClientApp(cfg, nil)
	for _, sample := range []struct {
		host, override string
		base, wantMode netdetect.Mode
		wantRelay      string
	}{
		{"other.test", "auto", netdetect.ModeBypass, netdetect.ModeBroadbandDedup, "primary"},
		{"local.test", "auto", netdetect.ModeBypass, netdetect.ModeBroadbandDedup, "local"},
		{"disabled.test", "auto", netdetect.ModeBypass, netdetect.ModeBypass, ""},
		{"other.test", "bypass", netdetect.ModeBypass, netdetect.ModeBypass, ""},
		{"other.test", "auto", netdetect.ModeMetered, netdetect.ModeMetered, "primary"},
		{"other.test", "auto", netdetect.ModeSatellite, netdetect.ModeSatellite, "primary"},
		{"local.test", "satellite-lossless", netdetect.ModeSatelliteLossless, netdetect.ModeSatelliteLossless, "local"},
		{"disabled.test", "broadband-dedup", netdetect.ModeBroadbandDedup, netdetect.ModeBroadbandDedup, "disabled"},
	} {
		app.setActiveProxyHost(sample.host)
		mode, relay := app.selectRoute(netdetect.Status{Override: sample.override, EffectiveMode: sample.base})
		var name string
		if relay != nil {
			name = relay.profile.Name
		}
		if mode != sample.wantMode || name != sample.wantRelay {
			test.Errorf("host=%s override=%s base=%s: got %s/%q, want %s/%q", sample.host, sample.override, sample.base, mode, name, sample.wantMode, sample.wantRelay)
		}
	}
	for _, profiles := range [][]RelayProfile{nil, {{BroadbandDedup: true}}, {{Default: true}}} {
		cfg.Relays = profiles
		mode, relay := NewClientApp(cfg, nil).selectRoute(netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeBypass})
		if mode != netdetect.ModeBypass || relay != nil {
			test.Errorf("expected bypass without an eligible default, got %s, %v", mode, relay)
		}
	}
}

func TestBroadbandMinBytesThreshold(t *testing.T) {
	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, certs.DefaultAllowedDomains, true)
	if err != nil {
		t.Fatal(err)
	}

	var directHits atomic.Int64
	var relayHits atomic.Int64
	originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer originSrv.Close()

	psk := newTestPSK(t)
	relayCache := protocol.NewChunkCache(16*1024*1024, time.Hour)
	relayRecipes := protocol.NewRecipeCache(64, time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", func(w http.ResponseWriter, r *http.Request) {
		relayHits.Add(1)
		frameBytes, _ := io.ReadAll(r.Body)
		meta, bodyBytes, mr, err := protocol.DecodeAndReconstructV2(frameBytes, relayCache, relayRecipes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if mr.BaseMissing || len(mr.Missing) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TokZip-Missing", "1")
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(mr)
			return
		}
		outReq, _ := http.NewRequestWithContext(r.Context(), meta.Method, originSrv.URL+"/v1internal:streamGenerateContent", bytes.NewReader(bodyBytes))
		resp, err := originSrv.Client().Do(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp := hex.EncodeToString(fpBytes[:])

	v2rayCfgPath := filepath.Join(tmp, "v2ray_config.json")
	_ = os.WriteFile(v2rayCfgPath, []byte(`{"outbounds":[{"tag":"proxy","protocol":"hysteria","settings":{"address":"relay-sg.example.test","port":44301}}]}`), 0o644)
	overrideFile := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(overrideFile, []byte("broadband-dedup\n"), 0o644)

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	app := NewClientApp(Config{
		ListenAddr:        proxyAddr,
		AdminAddr:         adminAddr,
		V2RayConfigPath:   v2rayCfgPath,
		BroadbandMinBytes: 65536,
		OverridePath:      overrideFile,
		Relays: []RelayProfile{
			{
				Name:            "relay-a",
				MatchHosts:      []string{"relay-sg.example.test"},
				RelayURL:        relaySrv.URL + "/v1/relay",
				RelayPSK:        psk,
				RelayCertSHA256: fp,
				BroadbandDedup:  true,
				DirectRelay:     true,
			},
		},
	}, ca)

	baseDirectTr := originSrv.Client().Transport.(*http.Transport).Clone()
	app.directClients = []*http.Client{{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			directHits.Add(1)
			r2 := r.Clone(r.Context())
			r2.URL.Scheme = "https"
			r2.URL.Host = strings.TrimPrefix(originSrv.URL, "https://")
			return baseDirectTr.RoundTrip(r2)
		}),
	}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx) }()
	time.Sleep(150 * time.Millisecond)

	caPool := caCertPool(t, filepath.Join(tmp, "ca.cer"))
	simClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socks5.Dial(ctx, proxyAddr, addr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: caPool},
			ForceAttemptHTTP2: true,
		},
	}

	// Small request (< 64 KB) must take direct-small and never hit relaySrv.
	rSmall, err := simClient.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{"hello":"world"}`))
	if err != nil {
		t.Fatalf("small req failed: %v", err)
	}
	_, _ = io.ReadAll(rSmall.Body)
	rSmall.Body.Close()
	if directHits.Load() != 1 || relayHits.Load() != 0 {
		t.Fatalf("expected directHits=1 relayHits=0 for small req, got direct=%d relay=%d", directHits.Load(), relayHits.Load())
	}

	// Large request (>= 64 KB) must go through relay:relay-a lossless.
	largeBody := fmt.Sprintf(`{"text":%q}`, strings.Repeat("tokzip-broadband-dedup-benchmark-segment-", 3000))
	rLarge, err := simClient.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent", "application/json", strings.NewReader(largeBody))
	if err != nil {
		t.Fatalf("large req failed: %v", err)
	}
	_, _ = io.ReadAll(rLarge.Body)
	rLarge.Body.Close()
	if relayHits.Load() != 1 {
		t.Fatalf("expected relayHits=1 for large req, got %d", relayHits.Load())
	}

	stResp, err := http.Get("http://" + adminAddr + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var stMap map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&stMap)
	stResp.Body.Close()
	recent, _ := stMap["recent"].([]any)
	if len(recent) < 2 {
		t.Fatalf("expected >= 2 recent entries, got %d", len(recent))
	}
	firstVia := recent[0].(map[string]any)["via"]
	secondVia := recent[1].(map[string]any)["via"]
	if firstVia != "direct-small" || secondVia != "relay:relay-a" {
		t.Fatalf("unexpected vias: first=%v second=%v", firstVia, secondVia)
	}
	if stMap["direct_small_requests"].(float64) != 1 {
		t.Fatalf("expected direct_small_requests=1, got %v", stMap["direct_small_requests"])
	}
	if recent[0].(map[string]any)["down_raw_bytes"].(float64) <= 0 {
		t.Fatalf("expected direct-small down_raw_bytes > 0, got %v", recent[0].(map[string]any)["down_raw_bytes"])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestStatsRelayDialAndDetection(test *testing.T) {
	for _, sample := range []struct {
		name, upstream, mode, wantDial string
		direct, detect                 bool
	}{
		{"direct relay with proxy", "127.0.0.1:10808", "metered", "direct", true, false},
		{"direct upstream", "direct", "metered", "direct", false, true},
		{"via proxy", "127.0.0.1:10808", "metered", "socks5", false, true},
		{"no active relay", "127.0.0.1:10808", "bypass", "", false, false},
	} {
		test.Run(sample.name, func(test *testing.T) {
			dir := test.TempDir()
			cfg := Config{UpstreamSOCKS5: sample.upstream, DirectRelay: sample.direct,
				RelayURL: "https://relay.test/v1/relay", OverridePath: filepath.Join(dir, "mode.override")}
			if sample.detect {
				cfg.V2RayConfigPath = filepath.Join(dir, "missing.json")
			}
			if err := os.WriteFile(cfg.OverridePath, []byte(sample.mode), 0o600); err != nil {
				test.Fatal(err)
			}
			stats := NewClientApp(cfg, nil).statsSnapshot(0)
			if stats["relay_dial"] != sample.wantDial || stats["proxy_detection_enabled"] != sample.detect {
				test.Fatalf("got dial=%v, detection=%v", stats["relay_dial"], stats["proxy_detection_enabled"])
			}
		})
	}
}

func TestStatsHistoryCapAndLimits(t *testing.T) {
	tmp := t.TempDir()
	ov := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(ov, []byte("bypass\n"), 0o644)

	app := NewClientApp(Config{OverridePath: ov}, nil)
	for i := 0; i < 215; i++ {
		app.recordHistory(ReqSummary{
			Time:       "10:00:00",
			Path:       fmt.Sprintf("/req-%03d", i),
			Mode:       "satellite",
			RawBytes:   1000,
			WireBytes:  100,
			SavedBytes: 900,
			SavedRatio: 90.0,
			Status:     200,
			TtfbMs:     12,
			ElapsedMs:  40,
			Via:        "relay:test",
		})
	}

	// Default limit -> latest 10 (indices 205..214)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	app.handleStats(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stats status=%d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected CORS *, got %q", got)
	}
	var defResp struct {
		HistoryTotal int          `json:"history_total"`
		StartedAt    string       `json:"started_at"`
		Recent       []ReqSummary `json:"recent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &defResp); err != nil {
		t.Fatal(err)
	}
	if defResp.HistoryTotal != 200 {
		t.Fatalf("expected history_total=200, got %d", defResp.HistoryTotal)
	}
	if _, err := time.Parse(time.RFC3339, defResp.StartedAt); err != nil {
		t.Fatalf("expected valid RFC3339 started_at, got %q: %v", defResp.StartedAt, err)
	}
	if len(defResp.Recent) != 10 {
		t.Fatalf("expected default recent len=10, got %d", len(defResp.Recent))
	}
	if defResp.Recent[0].Path != "/req-205" || defResp.Recent[9].Path != "/req-214" {
		t.Fatalf("unexpected default recent slice: first=%s last=%s", defResp.Recent[0].Path, defResp.Recent[9].Path)
	}

	// Explicit ?limit=200 -> all 200 entries (indices 015..214)
	rec200 := httptest.NewRecorder()
	app.handleStats(rec200, httptest.NewRequest(http.MethodGet, "/stats?limit=200", nil))
	var resp200 struct {
		Recent []ReqSummary `json:"recent"`
	}
	if err := json.Unmarshal(rec200.Body.Bytes(), &resp200); err != nil {
		t.Fatal(err)
	}
	if len(resp200.Recent) != 200 {
		t.Fatalf("expected limit=200 recent len=200, got %d", len(resp200.Recent))
	}
	if resp200.Recent[0].Path != "/req-015" || resp200.Recent[199].Path != "/req-214" {
		t.Fatalf("unexpected limit=200 slice: first=%s last=%s", resp200.Recent[0].Path, resp200.Recent[199].Path)
	}

	// ?limit=all -> 200 entries
	recAll := httptest.NewRecorder()
	app.handleStats(recAll, httptest.NewRequest(http.MethodGet, "/stats?limit=all", nil))
	var respAll struct {
		Recent []ReqSummary `json:"recent"`
	}
	_ = json.Unmarshal(recAll.Body.Bytes(), &respAll)
	if len(respAll.Recent) != 200 {
		t.Fatalf("expected limit=all recent len=200, got %d", len(respAll.Recent))
	}
}

func TestWarmTtfbAndDownlinkMetrics(t *testing.T) {
	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, certs.DefaultAllowedDomains, true)
	if err != nil {
		t.Fatal(err)
	}

	originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		time.Sleep(25 * time.Millisecond) // TTFB delay before headers
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			_, _ = fmt.Fprintf(w, "data: {\"chunk\":%d,\"pad\":\"%s\"}\n\n", i, strings.Repeat("tokzip-sse-payload-", 30))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
	}))
	defer originSrv.Close()

	psk := newTestPSK(t)
	relayCache := protocol.NewChunkCache(16*1024*1024, time.Hour)
	relayRecipes := protocol.NewRecipeCache(64, time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", func(w http.ResponseWriter, r *http.Request) {
		frameBytes, _ := io.ReadAll(r.Body)
		meta, bodyBytes, mr, err := protocol.DecodeAndReconstructV2(frameBytes, relayCache, relayRecipes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if mr.BaseMissing || len(mr.Missing) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TokZip-Missing", "1")
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(mr)
			return
		}
		outReq, _ := http.NewRequestWithContext(r.Context(), meta.Method, originSrv.URL+"/v1internal:streamGenerateContent?alt=sse", bytes.NewReader(bodyBytes))
		resp, err := originSrv.Client().Do(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.Header().Set("X-Relay-Encoding", "gzip")
		w.WriteHeader(resp.StatusCode)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		buf := make([]byte, 1024)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = gz.Write(buf[:n])
				_ = gz.Flush()
				if fl != nil {
					fl.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
		_ = gz.Close()
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp := hex.EncodeToString(fpBytes[:])

	overrideFile := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(overrideFile, []byte("satellite\n"), 0o644)

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	app := NewClientApp(Config{
		ListenAddr:      proxyAddr,
		AdminAddr:       adminAddr,
		RelayURL:        relaySrv.URL + "/v1/relay",
		RelayPSK:        psk,
		RelayCertSHA256: fp,
		DirectRelay:     true,
		OverridePath:    overrideFile,
	}, ca)
	app.directClients = []*http.Client{originSrv.Client()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx) }()
	time.Sleep(150 * time.Millisecond)

	caPool := caCertPool(t, filepath.Join(tmp, "ca.cer"))
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socks5.Dial(ctx, proxyAddr, addr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: caPool},
			ForceAttemptHTTP2: true,
		},
	}

	largeText := strings.Repeat("tokzip-warm-cache-benchmark-segment-", 5000)
	body1 := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":%q}]}]}`, largeText)
	body2 := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":%q},{"text":"turn 2"}]}]}`, largeText)

	r1, err := client.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body1))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(r1.Body)
	r1.Body.Close()

	r2, err := client.Post("https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body2))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(r2.Body)
	r2.Body.Close()

	stResp, err := http.Get("http://" + adminAddr + "/stats?limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer stResp.Body.Close()
	var st struct {
		WarmRequests     int64        `json:"warm_requests"`
		WarmRawBytes     int64        `json:"warm_raw_bytes"`
		WarmWireBytes    int64        `json:"warm_wire_bytes"`
		WarmSavedPercent float64      `json:"warm_saved_percent"`
		AvgTtfbMs        float64      `json:"avg_ttfb_ms"`
		HistoryTotal     int          `json:"history_total"`
		Recent           []ReqSummary `json:"recent"`
	}
	if err := json.NewDecoder(stResp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}

	if st.WarmRequests != 1 {
		t.Fatalf("expected warm_requests=1, got %d", st.WarmRequests)
	}
	if st.WarmRawBytes <= 0 || st.WarmWireBytes <= 0 || st.WarmSavedPercent <= 50 {
		t.Fatalf("unexpected warm metrics: raw=%d wire=%d pct=%.2f", st.WarmRawBytes, st.WarmWireBytes, st.WarmSavedPercent)
	}
	if st.AvgTtfbMs < 15 {
		t.Fatalf("expected avg_ttfb_ms >= 15, got %.2f", st.AvgTtfbMs)
	}
	if st.HistoryTotal != 2 || len(st.Recent) != 2 {
		t.Fatalf("expected 2 history items, got total=%d len=%d", st.HistoryTotal, len(st.Recent))
	}
	turn2 := st.Recent[1]
	if turn2.SavedBytes <= 0 || turn2.TtfbMs < 15 || turn2.TtfbMs >= turn2.ElapsedMs {
		t.Fatalf("unexpected turn2 summary timing/bytes: %+v", turn2)
	}
	if turn2.DownRawBytes <= turn2.DownWireBytes || turn2.DownSavedRatio <= 30 {
		t.Fatalf("unexpected turn2 downlink summary: %+v", turn2)
	}
}

func TestDashboardAndRelayHealthSecurity(t *testing.T) {
	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, certs.DefaultAllowedDomains, true)
	if err != nil {
		t.Fatal(err)
	}

	secretPSK1 := "SUPER_SECRET_RELAY_PSK_DO_NOT_LEAK_111"
	secretPSK2 := "SUPER_SECRET_RELAY_PSK_DO_NOT_LEAK_222"
	fakeCertFP := strings.Repeat("deadbeef", 8)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Auth") != secretPSK1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":              true,
			"version":         2,
			"reqs":            42,
			"raw_bytes":       100000,
			"wire_bytes":      5000,
			"down_raw_bytes":  20000,
			"down_wire_bytes": 3000,
			"missing_reqs":    2,
			"cache_chunks":    128,
			"cache_bytes":     1048576,
			"recipes_cached":  7,
			"secret_extra":    "should_not_pass_through",
		})
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp1 := hex.EncodeToString(fpBytes[:])

	overrideFile := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(overrideFile, []byte("satellite\n"), 0o644)

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	app := NewClientApp(Config{
		ListenAddr:   proxyAddr,
		AdminAddr:    adminAddr,
		OverridePath: overrideFile,
		Relays: []RelayProfile{
			{
				Name:            "relay-test",
				RelayURL:        relaySrv.URL + "/v1/relay",
				RelayPSK:        secretPSK1,
				RelayCertSHA256: fp1,
				DirectRelay:     true,
				Default:         true,
			},
			{
				Name:            "bad-cert-test",
				RelayURL:        relaySrv.URL + "/v1/relay",
				RelayPSK:        secretPSK2,
				RelayCertSHA256: fakeCertFP,
				DirectRelay:     true,
			},
		},
	}, ca)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx) }()
	time.Sleep(150 * time.Millisecond)

	// 1. GET / returns 200 text/html with zero CDN and zero secrets
	dashResp, err := http.Get("http://" + adminAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	dashBodyBytes, _ := io.ReadAll(dashResp.Body)
	dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status=%d", dashResp.StatusCode)
	}
	if ct := dashResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	dashBody := string(dashBodyBytes)
	if !strings.Contains(dashBody, "TokZip") {
		t.Fatalf("dashboard HTML missing expected title")
	}
	for _, forbidden := range []string{secretPSK1, secretPSK2, fp1, fakeCertFP, "http://", "https://"} {
		if strings.Contains(dashBody, forbidden) {
			t.Fatalf("dashboard HTML contains forbidden string %q", forbidden)
		}
	}

	// 2. Unknown path returns 404
	notFoundResp, err := http.Get("http://" + adminAddr + "/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown path, got %d", notFoundResp.StatusCode)
	}

	// 3. GET /relay-health returns safe JSON with zero PSK/cert/extra field leaks
	hzResp, err := http.Get("http://" + adminAddr + "/relay-health")
	if err != nil {
		t.Fatal(err)
	}
	hzBytes, _ := io.ReadAll(hzResp.Body)
	hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /relay-health status=%d", hzResp.StatusCode)
	}
	if got := hzResp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected CORS *, got %q", got)
	}
	hzRaw := string(hzBytes)
	for _, forbidden := range []string{secretPSK1, secretPSK2, fp1, fakeCertFP, "relay_psk", "relay_cert_sha256", "should_not_pass_through"} {
		if strings.Contains(hzRaw, forbidden) {
			t.Fatalf("/relay-health leaked forbidden string %q in %s", forbidden, hzRaw)
		}
	}

	var parsed RelayHealthResponse
	if err := json.Unmarshal(hzBytes, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Relays) != 2 {
		t.Fatalf("expected 2 relays, got %d", len(parsed.Relays))
	}
	r0 := parsed.Relays[0]
	if r0.Name != "relay-test" || !r0.OK || r0.CacheBytes != 1048576 || r0.CacheChunks != 128 || r0.MissingReqs != 2 || r0.Reqs != 42 || r0.RecipesCached != 7 || r0.Error != "" {
		t.Fatalf("unexpected healthy relay item: %+v", r0)
	}
	r1 := parsed.Relays[1]
	if r1.Name != "bad-cert-test" || r1.OK || r1.Error == "" {
		t.Fatalf("expected failed relay item with safe error, got %+v", r1)
	}

	// 4. CORS on /mode
	modeResp, err := http.Get("http://" + adminAddr + "/mode")
	if err != nil {
		t.Fatal(err)
	}
	modeResp.Body.Close()
	if got := modeResp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected CORS * on /mode, got %q", got)
	}
}

func TestCustomTargetDomainsEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, []string{"api.openai.com"}, true)
	if err != nil {
		t.Fatal(err)
	}

	var lastOriginBody atomic.Value
	var lastTarget atomic.Value
	originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastOriginBody.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer originSrv.Close()

	mockSOCKSAddr, passthroughTargetSeen := startMockSOCKS5(t, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nPASS")

	psk := newTestPSK(t)
	relayCache := protocol.NewChunkCache(16*1024*1024, time.Hour)
	relayRecipes := protocol.NewRecipeCache(64, time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Auth") != psk {
			http.NotFound(w, r)
			return
		}
		frameBytes, _ := io.ReadAll(r.Body)
		meta, bodyBytes, mr, err := protocol.DecodeAndReconstructV2(frameBytes, relayCache, relayRecipes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if mr.BaseMissing || len(mr.Missing) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TokZip-Missing", "1")
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(mr)
			return
		}
		lastTarget.Store(meta.Target)
		outReq, _ := http.NewRequestWithContext(r.Context(), meta.Method, originSrv.URL+"/v1/chat/completions", bytes.NewReader(bodyBytes))
		resp, err := originSrv.Client().Do(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp := hex.EncodeToString(fpBytes[:])

	overrideFile := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(overrideFile, []byte("satellite\n"), 0o644)

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	// Include one domain allowed by CA and one NOT permitted by CA; intersection must keep only api.openai.com.
	app := NewClientApp(Config{
		ListenAddr:      proxyAddr,
		AdminAddr:       adminAddr,
		UpstreamSOCKS5:  mockSOCKSAddr,
		RelayURL:        relaySrv.URL + "/v1/relay",
		RelayPSK:        psk,
		RelayCertSHA256: fp,
		TargetDomains:   []string{"api.openai.com", "unpermitted.example.test"},
		DirectRelay:     true,
		OverridePath:    overrideFile,
	}, ca)
	if !app.allowedDomains.Allows("api.openai.com") {
		t.Fatal("expected api.openai.com in allowedDomains")
	}
	if app.allowedDomains.Allows("unpermitted.example.test") || app.allowedDomains.Allows("daily-cloudcode-pa.googleapis.com") {
		t.Fatalf("unexpected extra domains in allowedDomains: %v", app.allowedDomains.List())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx) }()
	time.Sleep(150 * time.Millisecond)

	caPool := caCertPool(t, filepath.Join(tmp, "ca.cer"))
	simClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socks5.Dial(ctx, proxyAddr, addr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: caPool},
			ForceAttemptHTTP2: true,
		},
	}

	largeCtx := strings.Repeat("tokzip-openai-chat-context-segment-", 4000)
	turn1Body := fmt.Sprintf(`{"model":"gpt-4.1","messages":[{"role":"user","content":%q}]}`, largeCtx)
	turn2Body := fmt.Sprintf(`{"model":"gpt-4.1","messages":[{"role":"user","content":%q},{"role":"user","content":"follow up"}]}`, largeCtx)

	r1, err := simClient.Post("https://api.openai.com/v1/chat/completions", "application/json", strings.NewReader(turn1Body))
	if err != nil {
		t.Fatalf("OpenAI Turn 1 failed: %v", err)
	}
	_, _ = io.ReadAll(r1.Body)
	r1.Body.Close()
	if got, _ := lastOriginBody.Load().(string); got != turn1Body {
		t.Fatalf("OpenAI Turn 1 body mismatch")
	}

	r2, err := simClient.Post("https://api.openai.com/v1/chat/completions", "application/json", strings.NewReader(turn2Body))
	if err != nil {
		t.Fatalf("OpenAI Turn 2 failed: %v", err)
	}
	_, _ = io.ReadAll(r2.Body)
	r2.Body.Close()
	if got, _ := lastOriginBody.Load().(string); got != turn2Body {
		t.Fatalf("OpenAI Turn 2 body mismatch")
	}
	if gotTarget, _ := lastTarget.Load().(string); gotTarget != "https://api.openai.com/v1/chat/completions" {
		t.Fatalf("unexpected relay target %q", gotTarget)
	}

	stResp, err := http.Get("http://" + adminAddr + "/stats?limit=10")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		InferenceRequests int64        `json:"inference_requests"`
		WarmRequests      int64        `json:"warm_requests"`
		WarmSavedPercent  float64      `json:"warm_saved_percent"`
		RecipeDeltaHits   int64        `json:"recipe_delta_hits"`
		Recent            []ReqSummary `json:"recent"`
	}
	if err := json.NewDecoder(stResp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	stResp.Body.Close()
	if st.InferenceRequests != 2 {
		t.Fatalf("expected inference_requests=2 for /v1/chat/completions, got %d", st.InferenceRequests)
	}
	if st.WarmRequests != 1 || st.WarmSavedPercent < 50 {
		t.Fatalf("expected Turn 2 warm dedup, got warmReqs=%d warmSaved=%.2f%%", st.WarmRequests, st.WarmSavedPercent)
	}
	if st.RecipeDeltaHits < 1 {
		t.Fatalf("expected recipe_delta_hits >= 1, got %d", st.RecipeDeltaHits)
	}

	// Non-allowlisted domain (including a default Google domain not in custom CA/target_domains) must passthrough zero-decrypt via mockSOCKS.
	ptConn, err := socks5.Dial(context.Background(), proxyAddr, "daily-cloudcode-pa.googleapis.com:443")
	if err != nil {
		t.Fatalf("passthrough dial failed: %v", err)
	}
	ptResp, _ := io.ReadAll(ptConn)
	ptConn.Close()
	if !strings.Contains(string(ptResp), "PASS") {
		t.Fatalf("expected passthrough echo PASS, got %q", string(ptResp))
	}
	if gotTarget, _ := passthroughTargetSeen.Load().(string); gotTarget != "daily-cloudcode-pa.googleapis.com:443" {
		t.Fatalf("expected passthrough target daily-cloudcode-pa.googleapis.com:443, got %v", gotTarget)
	}
}

func TestDirectUpstreamWithoutSOCKS5(t *testing.T) {
	// Verify resolveUpstreamSOCKS5 default rules
	if got := resolveUpstreamSOCKS5(Config{DirectRelay: true}); got != "direct" {
		t.Fatalf("expected direct when DirectRelay=true and UpstreamSOCKS5 empty, got %q", got)
	}
	if got := resolveUpstreamSOCKS5(Config{Relays: []RelayProfile{{DirectRelay: true}}}); got != "direct" {
		t.Fatalf("expected direct when all relays have DirectRelay=true, got %q", got)
	}
	if got := resolveUpstreamSOCKS5(Config{Relays: []RelayProfile{{DirectRelay: true}, {DirectRelay: false}}}); got != "127.0.0.1:10808" {
		t.Fatalf("expected default 127.0.0.1:10808 when not all relays DirectRelay, got %q", got)
	}
	if got := resolveUpstreamSOCKS5(Config{}); got != "127.0.0.1:10808" {
		t.Fatalf("expected default 127.0.0.1:10808 for empty config, got %q", got)
	}

	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, []string{"api.anthropic.com"}, true)
	if err != nil {
		t.Fatal(err)
	}

	// Direct TCP target server for non-allowlisted passthrough without any SOCKS5 server
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.WriteString(conn, "DIRECT_TCP_OK")
			}(c)
		}
	}()

	originSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"type":"message","content":[{"text":"ok"}]}`)
	}))
	defer originSrv.Close()

	psk := newTestPSK(t)
	relayCache := protocol.NewChunkCache(16*1024*1024, time.Hour)
	relayRecipes := protocol.NewRecipeCache(64, time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Auth") != psk {
			http.NotFound(w, r)
			return
		}
		frameBytes, _ := io.ReadAll(r.Body)
		meta, bodyBytes, mr, err := protocol.DecodeAndReconstructV2(frameBytes, relayCache, relayRecipes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if mr.BaseMissing || len(mr.Missing) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TokZip-Missing", "1")
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(mr)
			return
		}
		outReq, _ := http.NewRequestWithContext(r.Context(), meta.Method, originSrv.URL+"/v1/messages", bytes.NewReader(bodyBytes))
		resp, err := originSrv.Client().Do(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp := hex.EncodeToString(fpBytes[:])

	overrideFile := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(overrideFile, []byte("satellite\n"), 0o644)

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	app := NewClientApp(Config{
		ListenAddr:      proxyAddr,
		AdminAddr:       adminAddr,
		UpstreamSOCKS5:  "direct",
		RelayURL:        relaySrv.URL + "/v1/relay",
		RelayPSK:        psk,
		RelayCertSHA256: fp,
		TargetDomains:   []string{"api.anthropic.com"},
		DirectRelay:     true,
		OverridePath:    overrideFile,
	}, ca)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx) }()
	time.Sleep(150 * time.Millisecond)

	caPool := caCertPool(t, filepath.Join(tmp, "ca.cer"))
	simClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socks5.Dial(ctx, proxyAddr, addr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: caPool},
			ForceAttemptHTTP2: true,
		},
	}

	// 1. Intercepted /v1/messages accelerates via direct relay without SOCKS5
	resp, err := simClient.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("direct relay request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"message"`) {
		t.Fatalf("unexpected direct relay response: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. Non-allowlisted target connects directly via TCP net.Dialer (no SOCKS5!)
	ptConn, err := socks5.Dial(context.Background(), proxyAddr, echoLn.Addr().String())
	if err != nil {
		t.Fatalf("direct passthrough dial failed: %v", err)
	}
	ptBody, _ := io.ReadAll(ptConn)
	ptConn.Close()
	if string(ptBody) != "DIRECT_TCP_OK" {
		t.Fatalf("expected DIRECT_TCP_OK from direct passthrough, got %q", string(ptBody))
	}

	// 3. /stats confirms /v1/messages counted as inference request & upstream_direct=true
	stResp, err := http.Get("http://" + adminAddr + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		InferenceRequests int64 `json:"inference_requests"`
		UpstreamDirect    bool  `json:"upstream_direct"`
		PassthroughConns  int64 `json:"passthrough_conns"`
	}
	if err := json.NewDecoder(stResp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	stResp.Body.Close()
	if st.InferenceRequests != 1 || !st.UpstreamDirect || st.PassthroughConns < 1 {
		t.Fatalf("unexpected direct upstream stats: %+v", st)
	}
}

func TestOrigin428WithoutMarkerDoesNotRetry(t *testing.T) {
	tmp := t.TempDir()
	ca, _, err := certs.GenerateAndSaveCA(tmp, []string{"api.openai.com"}, true)
	if err != nil {
		t.Fatal(err)
	}

	psk := newTestPSK(t)
	var relayAttempts atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		relayAttempts.Add(1)
		// Origin 428 forwarded by relay: NO X-TokZip-Missing header
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPreconditionRequired)
		_, _ = io.WriteString(w, `{"error":"origin precondition required"}`)
	})
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	fpBytes := sha256.Sum256(relaySrv.Certificate().Raw)
	fp := hex.EncodeToString(fpBytes[:])

	overrideFile := filepath.Join(tmp, "mode.override")
	_ = os.WriteFile(overrideFile, []byte("satellite\n"), 0o644)

	lnP, _ := net.Listen("tcp", "127.0.0.1:0")
	proxyAddr := lnP.Addr().String()
	_ = lnP.Close()
	lnA, _ := net.Listen("tcp", "127.0.0.1:0")
	adminAddr := lnA.Addr().String()
	_ = lnA.Close()

	app := NewClientApp(Config{
		ListenAddr:      proxyAddr,
		AdminAddr:       adminAddr,
		UpstreamSOCKS5:  "direct",
		RelayURL:        relaySrv.URL + "/v1/relay",
		RelayPSK:        psk,
		RelayCertSHA256: fp,
		TargetDomains:   []string{"api.openai.com"},
		DirectRelay:     true,
		OverridePath:    overrideFile,
	}, ca)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx) }()
	time.Sleep(150 * time.Millisecond)

	caPool := caCertPool(t, filepath.Join(tmp, "ca.cer"))
	simClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socks5.Dial(ctx, proxyAddr, addr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: caPool},
			ForceAttemptHTTP2: true,
		},
	}

	resp, err := simClient.Post("https://api.openai.com/v1/responses", "application/json", strings.NewReader(`{"input":"hello"}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 passed through from origin, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "origin precondition required") {
		t.Fatalf("unexpected body: %q", string(body))
	}
	if relayAttempts.Load() != 1 {
		t.Fatalf("expected exactly 1 relay POST (no 428 retry without X-TokZip-Missing: 1), got %d", relayAttempts.Load())
	}
	if app.failOpenReqs.Load() != 0 {
		t.Fatalf("expected fail_open_requests=0, got %d", app.failOpenReqs.Load())
	}
}
