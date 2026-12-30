package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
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

	"github.com/wangwingzero/tokzip/internal/netdetect"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

func writeHintFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeHintJSON(t *testing.T, loc, ssid string, overseas bool, updatedAt time.Time) []byte {
	t.Helper()
	data, err := json.Marshal(RegionHint{
		Loc:        loc,
		SSID:       ssid,
		IsOverseas: overseas,
		Reason:     "test",
		UpdatedAt:  updatedAt.UTC().Format(time.RFC3339Nano),
		Source:     "unit-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRegionDirectStatePrecedence(t *testing.T) {
	now := time.Now().UTC()
	dir := t.TempDir()
	modeOverride := filepath.Join(dir, "mode.override")
	routeOverride := filepath.Join(dir, "route.override")
	hintPath := filepath.Join(dir, "network-region.json")
	writeHintFile(t, modeOverride, []byte("broadband-dedup"))
	writeHintFile(t, hintPath, makeHintJSON(t, "UZ", "Hotel-TAS", true, now))

	newApp := func(upstream string, autoDirect bool) *ClientApp {
		return NewClientApp(Config{
			UpstreamSOCKS5:    upstream,
			RegionAutoDirect:  autoDirect,
			RegionHintPath:    hintPath,
			RouteOverridePath: routeOverride,
			OverridePath:      modeOverride,
		}, nil)
	}

	// 1. upstream=direct always wins.
	appDirect := newApp("direct", false)
	if rs := appDirect.regionDirectState(netdetect.Status{EffectiveMode: netdetect.ModeSatellite, InitialRTO: 3000}, now); !rs.Active || rs.Reason != "upstream-direct" {
		t.Fatalf("upstream-direct failed: %+v", rs)
	}

	// 2. Satellite / satellite-lossless / InitialRTO >= 1500 ALWAYS forces proxy, even with valid UZ hint and manual direct override.
	app := newApp("127.0.0.1:10808", true)
	if _, err := app.writeRouteOverride("direct"); err != nil {
		t.Fatal(err)
	}
	for _, st := range []netdetect.Status{
		{EffectiveMode: netdetect.ModeSatellite, InitialRTO: 1000, SSID: "Hotel-TAS"},
		{EffectiveMode: netdetect.ModeSatelliteLossless, InitialRTO: 1000, SSID: "Hotel-TAS"},
		{EffectiveMode: netdetect.ModeBroadbandDedup, InitialRTO: 1500, SSID: "Hotel-TAS"},
		{EffectiveMode: netdetect.ModeBypass, InitialRTO: 2000, SSID: "Hotel-TAS"},
	} {
		rs := app.regionDirectState(st, now)
		if rs.Active || rs.Reason != "satellite-forced-proxy" {
			t.Fatalf("satellite should force proxy for %+v, got %+v", st, rs)
		}
	}

	// 3. Manual override=direct forces direct when not satellite.
	nonSat := netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, InitialRTO: 1000, SSID: "Other"}
	if rs := app.regionDirectState(nonSat, now); !rs.Active || rs.Reason != "manual-direct" || rs.Override != "direct" {
		t.Fatalf("manual-direct failed: %+v", rs)
	}

	// 4. Manual override=proxy forces proxy even with matching overseas hint.
	if _, err := app.writeRouteOverride("proxy"); err != nil {
		t.Fatal(err)
	}
	matching := netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, InitialRTO: 1000, SSID: "hotel-tas"}
	if rs := app.regionDirectState(matching, now); rs.Active || rs.Reason != "manual-proxy" || rs.Override != "proxy" {
		t.Fatalf("manual-proxy failed: %+v", rs)
	}

	// 5. Disabled returns disabled when override=auto.
	if _, err := app.writeRouteOverride("auto"); err != nil {
		t.Fatal(err)
	}
	disabledApp := newApp("127.0.0.1:10808", false)
	if rs := disabledApp.regionDirectState(matching, now); rs.Active || rs.Reason != "disabled" {
		t.Fatalf("disabled failed: %+v", rs)
	}

	// 6. Valid overseas regions match case-insensitively on SSID.
	for _, loc := range []string{"UZ", "JP", "SG", "US"} {
		writeHintFile(t, hintPath, makeHintJSON(t, loc, "Hotel-TAS", true, now))
		rs := app.regionDirectState(matching, now)
		if !rs.Active || rs.Region != loc || rs.Reason != "overseas-hint-matched" {
			t.Fatalf("region %s should match, got %+v", loc, rs)
		}
	}

	// 7. UTF-8 BOM in network-region.json parses cleanly.
	bomData := append([]byte("\ufeff"), makeHintJSON(t, "jp", "Hotel-TAS", true, now)...)
	writeHintFile(t, hintPath, bomData)
	if rs := app.regionDirectState(matching, now); !rs.Active || rs.Region != "JP" || rs.Reason != "overseas-hint-matched" {
		t.Fatalf("UTF-8 BOM hint failed: %+v", rs)
	}

	// 8. Blocked regions always return active=false.
	for _, loc := range []string{"CN", "HK", "MO", "RU", "BY", "KP", "IR", "SY", "CU", "INFLIGHT", "OVERSEAS", "UNKNOWN", ""} {
		writeHintFile(t, hintPath, makeHintJSON(t, loc, "Hotel-TAS", true, now))
		rs := app.regionDirectState(matching, now)
		if rs.Active || rs.Reason != "region-blocked" {
			t.Fatalf("region %q must be blocked, got %+v", loc, rs)
		}
	}

	// 9. is_overseas=false.
	writeHintFile(t, hintPath, makeHintJSON(t, "JP", "Hotel-TAS", false, now))
	if rs := app.regionDirectState(matching, now); rs.Active || rs.Reason != "hint-not-overseas" {
		t.Fatalf("hint-not-overseas failed: %+v", rs)
	}

	// 10. SSID mismatch and empty SSID.
	writeHintFile(t, hintPath, makeHintJSON(t, "UZ", "Hotel-TAS", true, now))
	for _, ssid := range []string{"", "   ", "Home-WiFi"} {
		st := netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, InitialRTO: 1000, SSID: ssid}
		if rs := app.regionDirectState(st, now); rs.Active || rs.Reason != "ssid-mismatch" {
			t.Fatalf("ssid %q should mismatch, got %+v", ssid, rs)
		}
	}

	// 11. Expired (>24h), future (>5m), corrupt, missing hint.
	writeHintFile(t, hintPath, makeHintJSON(t, "UZ", "Hotel-TAS", true, now.Add(-24*time.Hour-time.Minute)))
	if rs := app.regionDirectState(matching, now); rs.Active || rs.Reason != "hint-missing-or-expired" {
		t.Fatalf("expired hint should fail: %+v", rs)
	}
	writeHintFile(t, hintPath, makeHintJSON(t, "UZ", "Hotel-TAS", true, now.Add(6*time.Minute)))
	if rs := app.regionDirectState(matching, now); rs.Active || rs.Reason != "hint-missing-or-expired" {
		t.Fatalf("future hint should fail: %+v", rs)
	}
	writeHintFile(t, hintPath, []byte("{bad-json"))
	if rs := app.regionDirectState(matching, now); rs.Active || rs.Reason != "hint-missing-or-expired" {
		t.Fatalf("corrupt hint should fail: %+v", rs)
	}
	if err := os.Remove(hintPath); err != nil {
		t.Fatal(err)
	}
	if rs := app.regionDirectState(matching, now); rs.Active || rs.Reason != "hint-missing-or-expired" {
		t.Fatalf("missing hint should fail: %+v", rs)
	}
}

func TestHandleRouteEndpoint(t *testing.T) {
	dir := t.TempDir()
	modeOverride := filepath.Join(dir, "mode.override")
	routeOverride := filepath.Join(dir, "route.override")
	hintPath := filepath.Join(dir, "network-region.json")
	writeHintFile(t, modeOverride, []byte("broadband-dedup"))
	app := NewClientApp(Config{
		UpstreamSOCKS5:    "127.0.0.1:10808",
		RegionAutoDirect:  true,
		RegionHintPath:    hintPath,
		RouteOverridePath: routeOverride,
		OverridePath:      modeOverride,
		RelayURL:          "https://relay.example.test/v1/relay",
	}, nil)
	defer app.closeIdleConnections()

	setCooldowns := func() {
		future := time.Now().Add(time.Minute).UnixNano()
		app.upstreamDirectCooldownUntil.Store(future)
		app.defaultRelay.directCooldownUntil.Store(future)
	}

	// Valid POST set=direct clears cooldowns and persists route.override.
	setCooldowns()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/route?set=direct", nil)
	app.handleRoute(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST direct status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rs RouteState
	if err := json.Unmarshal(rec.Body.Bytes(), &rs); err != nil {
		t.Fatal(err)
	}
	if rs.Override != "direct" || !rs.Active || rs.Reason != "manual-direct" {
		t.Fatalf("unexpected direct RouteState: %+v", rs)
	}
	if app.inUpstreamDirectCooldown(time.Now()) || app.defaultRelay.inDirectCooldown(time.Now()) {
		t.Fatal("expected handleRoute to clear direct cooldowns")
	}

	// Valid POST set=proxy.
	setCooldowns()
	rec = httptest.NewRecorder()
	app.handleRoute(rec, httptest.NewRequest(http.MethodPost, "/route?set=proxy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST proxy status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rs); err != nil {
		t.Fatal(err)
	}
	if rs.Override != "proxy" || rs.Active || rs.Reason != "manual-proxy" {
		t.Fatalf("unexpected proxy RouteState: %+v", rs)
	}
	if app.inUpstreamDirectCooldown(time.Now()) || app.defaultRelay.inDirectCooldown(time.Now()) {
		t.Fatal("expected handleRoute proxy to clear cooldowns")
	}

	// Valid POST set=auto.
	rec = httptest.NewRecorder()
	app.handleRoute(rec, httptest.NewRequest(http.MethodPost, "/route?set=auto", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST auto status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rs); err != nil {
		t.Fatal(err)
	}
	if rs.Override != "auto" || rs.Active {
		t.Fatalf("unexpected auto RouteState: %+v", rs)
	}

	// Invalid set value (including empty / whitespace) returns 400.
	for _, target := range []string{"/route?set=bogus", "/route?set=", "/route?set=%20"} {
		rec = httptest.NewRecorder()
		app.handleRoute(rec, httptest.NewRequest(http.MethodPost, target, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", target, rec.Code)
		}
	}

	// GET with ?set= must be rejected with 405 (CSRF defense).
	rec = httptest.NewRecorder()
	app.handleRoute(rec, httptest.NewRequest(http.MethodGet, "/route?set=direct", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /route?set=direct, got %d", rec.Code)
	}
	if aca := rec.Header().Get("Access-Control-Allow-Origin"); aca != "" {
		t.Fatalf("expected no wildcard CORS header on /route, got %q", aca)
	}

	// GET returns JSON RouteState without wildcard CORS.
	rec = httptest.NewRecorder()
	app.handleRoute(rec, httptest.NewRequest(http.MethodGet, "/route", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /route status=%d", rec.Code)
	}
	if aca := rec.Header().Get("Access-Control-Allow-Origin"); aca != "" {
		t.Fatalf("expected no wildcard CORS header on GET /route, got %q", aca)
	}
}

func TestSelectRouteStableAcrossTransientFlickers(t *testing.T) {
	dir := t.TempDir()
	modeOverride := filepath.Join(dir, "mode.override")
	routeOverride := filepath.Join(dir, "route.override")
	hintPath := filepath.Join(dir, "network-region.json")
	writeHintFile(t, modeOverride, []byte("broadband-dedup"))
	writeHintFile(t, hintPath, makeHintJSON(t, "UZ", "Hotel-TAS", true, time.Now().UTC()))

	app := NewClientApp(Config{
		UpstreamSOCKS5:    "127.0.0.1:10808",
		RegionAutoDirect:  true,
		RegionHintPath:    hintPath,
		RouteOverridePath: routeOverride,
		OverridePath:      modeOverride,
		RelayURL:          "https://relay.example.test/v1/relay",
	}, nil)
	defer app.closeIdleConnections()

	setCooldowns := func() {
		future := time.Now().Add(time.Minute).UnixNano()
		app.upstreamDirectCooldownUntil.Store(future)
		app.defaultRelay.directCooldownUntil.Store(future)
	}

	// 1. WlanCost flickering Unrestricted -> Unknown -> Unrestricted keeps cooldown intact (no flush).
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Unrestricted", SSID: "Home"})
	setCooldowns()
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Unknown", SSID: "Home"})
	if !app.defaultRelay.inDirectCooldown(time.Now()) || !app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatal("WlanCost Unknown flicker must not flush idle conns or clear cooldown")
	}
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Unrestricted", SSID: "Home"})
	if !app.defaultRelay.inDirectCooldown(time.Now()) || !app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatal("WlanCost Unrestricted recovery must not flush idle conns or clear cooldown")
	}

	// 2. SSID flickering empty while regionDirectActive stays false keeps cooldown intact.
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Unrestricted", SSID: ""})
	if !app.defaultRelay.inDirectCooldown(time.Now()) || !app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatal("transient empty SSID (inactive direct) must not flush or clear cooldown")
	}
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Unrestricted", SSID: "Home"})
	if !app.defaultRelay.inDirectCooldown(time.Now()) || !app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatal("SSID recovery must not flush or clear cooldown")
	}

	// 3. Genuine SSID / regionDirectActive change clears cooldown (flushes idle conns).
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Unrestricted", SSID: "Hotel-TAS"})
	if app.defaultRelay.inDirectCooldown(time.Now()) || app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatal("genuine SSID/regionDirectActive transition must flush and clear cooldown")
	}

	// 4. Genuine WlanCost change Unrestricted -> Fixed clears cooldown.
	setCooldowns()
	app.selectRoute(netdetect.Status{EffectiveMode: netdetect.ModeBroadbandDedup, Override: "broadband-dedup", WlanCost: "Fixed", SSID: "Hotel-TAS"})
	if app.defaultRelay.inDirectCooldown(time.Now()) || app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatal("genuine WlanCost change to Fixed must flush and clear cooldown")
	}
}

func TestDynamicDirectTLSAndPassthrough(t *testing.T) {
	oldTimeout := relayDirectDialTimeout
	oldCooldown := relayDirectFallbackCooldown
	relayDirectDialTimeout = 200 * time.Millisecond
	relayDirectFallbackCooldown = 500 * time.Millisecond
	t.Cleanup(func() {
		relayDirectDialTimeout = oldTimeout
		relayDirectFallbackCooldown = oldCooldown
	})

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	// Proxy that forwards to target or overrideTarget.
	var proxyHits atomic.Int64
	var proxyTarget atomic.Value
	proxyTarget.Store(server.Listener.Addr().String())
	var proxyReject atomic.Bool
	proxy := relayTestListener(t)
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				if proxyReject.Load() {
					return
				}
				br := bufio.NewReader(client)
				_, _, isSOCKS, err := socks5.AcceptClientProxy(client, br)
				if err != nil || !isSOCKS {
					return
				}
				proxyHits.Add(1)
				up, err := net.DialTimeout("tcp", proxyTarget.Load().(string), time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, br) }()
				_, _ = io.Copy(client, up)
			}(c)
		}
	}()

	dir := t.TempDir()
	modeOverride := filepath.Join(dir, "mode.override")
	routeOverride := filepath.Join(dir, "route.override")
	hintPath := filepath.Join(dir, "network-region.json")
	writeHintFile(t, modeOverride, []byte("broadband-dedup"))
	writeHintFile(t, routeOverride, []byte("proxy"))

	pin := fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
	app := NewClientApp(Config{
		UpstreamSOCKS5:    proxy.Addr().String(),
		RegionAutoDirect:  true,
		RegionHintPath:    hintPath,
		RouteOverridePath: routeOverride,
		OverridePath:      modeOverride,
		Relays: []RelayProfile{{
			Name:            "dyn-relay",
			RelayURL:        "https://" + server.Listener.Addr().String() + "/v1/relay",
			RelayCertSHA256: pin,
			Default:         true,
			BroadbandDedup:  true,
		}},
	}, nil)
	defer app.closeIdleConnections()

	tlsCfg := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	dialTLS := app.dynamicDirectTLSWithConfig(proxy.Addr().String(), tlsCfg)

	// 1. Region inactive (manual-proxy) -> dynamicDirectTLS & dialPassthrough go straight to SOCKS5.
	conn, err := dialTLS(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("inactive dynamicDirectTLS failed: %v", err)
	}
	conn.Close()
	if proxyHits.Load() != 1 || app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatalf("inactive dynamicDirectTLS should use SOCKS5 without cooldown: proxy=%d cooldown=%t",
			proxyHits.Load(), app.inUpstreamDirectCooldown(time.Now()))
	}

	pconn, err := app.dialPassthrough(t.Context(), server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("inactive dialPassthrough failed: %v", err)
	}
	pconn.Close()
	if proxyHits.Load() != 2 {
		t.Fatalf("inactive dialPassthrough should use SOCKS5: proxy=%d", proxyHits.Load())
	}

	// Verify statsSnapshot reports dynamic fields cleanly.
	snap := app.statsSnapshot(0)
	if snap["relay_dial"] != "socks5" || snap["relay_fallback_enabled"] != true ||
		snap["route_override"] != "proxy" || snap["route_reason"] != "manual-proxy" ||
		snap["overseas_direct_active"] != false {
		t.Fatalf("unexpected statsSnapshot (proxy): %+v", snap)
	}

	// 2. Region active (manual-direct) -> direct succeeds without touching SOCKS5.
	if _, err := app.writeRouteOverride("direct"); err != nil {
		t.Fatal(err)
	}
	snap = app.statsSnapshot(0)
	if snap["relay_dial"] != "direct" || snap["overseas_direct_active"] != true || snap["route_reason"] != "manual-direct" {
		t.Fatalf("unexpected statsSnapshot (direct): %+v", snap)
	}
	conn, err = dialTLS(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("active direct dynamicDirectTLS failed: %v", err)
	}
	conn.Close()
	if proxyHits.Load() != 2 {
		t.Fatalf("active direct should bypass SOCKS5: proxy=%d", proxyHits.Load())
	}
	pconn, err = app.dialPassthrough(t.Context(), server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("active direct dialPassthrough failed: %v", err)
	}
	pconn.Close()
	if proxyHits.Load() != 2 {
		t.Fatalf("active direct passthrough should bypass SOCKS5: proxy=%d", proxyHits.Load())
	}

	// 3. Active direct with broken listener -> falls back to SOCKS5 and opens cooldown.
	broken := relayTestListener(t)
	var brokenHits atomic.Int64
	go func() {
		for {
			c, err := broken.Accept()
			if err != nil {
				return
			}
			brokenHits.Add(1)
			_ = c.Close()
		}
	}()
	conn, err = dialTLS(t.Context(), "tcp", broken.Addr().String())
	if err != nil {
		t.Fatalf("fallback dynamicDirectTLS failed: %v", err)
	}
	conn.Close()
	if brokenHits.Load() != 1 || proxyHits.Load() != 3 || !app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatalf("expected fallback + cooldown: broken=%d proxy=%d cooldown=%t",
			brokenHits.Load(), proxyHits.Load(), app.inUpstreamDirectCooldown(time.Now()))
	}

	// 4. During cooldown, dialPassthrough skips direct and uses SOCKS5.
	pconn, err = app.dialPassthrough(t.Context(), broken.Addr().String())
	if err != nil {
		t.Fatalf("cooldown dialPassthrough failed: %v", err)
	}
	pconn.Close()
	if brokenHits.Load() != 1 || proxyHits.Load() != 4 {
		t.Fatalf("cooldown passthrough should skip direct: broken=%d proxy=%d", brokenHits.Load(), proxyHits.Load())
	}

	// 5. During cooldown, if SOCKS5 fails, cooldown clears and direct is attempted once.
	proxyReject.Store(true)
	if _, err := dialTLS(t.Context(), "tcp", broken.Addr().String()); err == nil {
		t.Fatal("expected error when both SOCKS5 and direct fail")
	}
	if brokenHits.Load() != 2 || app.inUpstreamDirectCooldown(time.Now()) {
		t.Fatalf("expected cooldown clear + single direct attempt: broken=%d cooldown=%t",
			brokenHits.Load(), app.inUpstreamDirectCooldown(time.Now()))
	}
	proxyReject.Store(false)

	// 6. Pin mismatch on relay directThenSOCKS5Dynamic NEVER falls back or sets cooldown.
	badApp := NewClientApp(Config{
		UpstreamSOCKS5:    proxy.Addr().String(),
		RegionAutoDirect:  true,
		RegionHintPath:    hintPath,
		RouteOverridePath: routeOverride,
		OverridePath:      modeOverride,
		Relays: []RelayProfile{{
			Name:            "bad-pin-dyn",
			RelayURL:        "https://" + server.Listener.Addr().String() + "/v1/relay",
			RelayCertSHA256: strings.Repeat("0", 64),
			Default:         true,
			BroadbandDedup:  true,
		}},
	}, nil)
	defer badApp.closeIdleConnections()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.Listener.Addr().String()+"/healthz", nil)
	if _, err := badApp.defaultRelay.nextFastClient().Do(req); err == nil {
		t.Fatal("expected pin mismatch error")
	}
	if badApp.defaultRelay.inDirectCooldown(time.Now()) || proxyHits.Load() != 4 {
		t.Fatalf("pin mismatch must never fallback or set cooldown: cooldown=%t proxy=%d",
			badApp.defaultRelay.inDirectCooldown(time.Now()), proxyHits.Load())
	}

	// 7. directThenSOCKS5Dynamic skips direct when shouldDirect returns false (without touching cooldown).
	if _, err := app.writeRouteOverride("proxy"); err != nil {
		t.Fatal(err)
	}
	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.Listener.Addr().String()+"/healthz", nil)
	resp, err := app.defaultRelay.nextFastClient().Do(req2)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy-forced relay request failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()
	if proxyHits.Load() != 5 || app.defaultRelay.viaFallback.Load() || app.defaultRelay.inDirectCooldown(time.Now()) {
		t.Fatalf("proxy-forced relay should go via SOCKS5 with viaFallback=false: proxy=%d viaFB=%t cooldown=%t",
			proxyHits.Load(), app.defaultRelay.viaFallback.Load(), app.defaultRelay.inDirectCooldown(time.Now()))
	}

	// 8a. Option A: region_auto_direct=true + direct_relay=true + satellite ALWAYS forces SOCKS5.
	satMode := filepath.Join(dir, "sat-mode.override")
	satRoute := filepath.Join(dir, "sat-route.override")
	writeHintFile(t, satMode, []byte("satellite"))
	satAutoApp := NewClientApp(Config{
		UpstreamSOCKS5:    proxy.Addr().String(),
		RegionAutoDirect:  true,
		OverridePath:      satMode,
		RouteOverridePath: satRoute,
		RegionHintPath:    hintPath,
		Relays: []RelayProfile{{
			Name:            "sat-auto-direct-relay",
			RelayURL:        "https://" + server.Listener.Addr().String() + "/v1/relay",
			RelayCertSHA256: pin,
			DirectRelay:     true,
			SOCKS5Fallback:  false,
			Default:         true,
		}},
	}, nil)
	defer satAutoApp.closeIdleConnections()
	satReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.Listener.Addr().String()+"/healthz", nil)
	satResp, err := satAutoApp.defaultRelay.nextFastClient().Do(satReq)
	if err != nil || satResp.StatusCode != http.StatusOK {
		t.Fatalf("satellite (region_auto_direct=true) forced SOCKS5 failed: resp=%v err=%v", satResp, err)
	}
	satResp.Body.Close()
	if proxyHits.Load() != 6 {
		t.Fatalf("satellite with region_auto_direct=true must force SOCKS5 even with direct_relay=true: proxy=%d", proxyHits.Load())
	}
	satSnap := satAutoApp.statsSnapshot(0)
	if satSnap["relay_dial"] != "socks5" || satSnap["route_reason"] != "satellite-forced-proxy" || satSnap["relay_fallback_active"] != false {
		t.Fatalf("unexpected satellite statsSnapshot: %+v", satSnap)
	}

	// 8b. Option A: legacy region_auto_direct=false + direct_relay=true + route.override=auto keeps direct-to-relay in satellite,
	// while manual-proxy still forces SOCKS5.
	satLegacyRoute := filepath.Join(dir, "sat-legacy-route.override")
	satLegacyApp := NewClientApp(Config{
		UpstreamSOCKS5:    proxy.Addr().String(),
		RegionAutoDirect:  false,
		OverridePath:      satMode,
		RouteOverridePath: satLegacyRoute,
		Relays: []RelayProfile{{
			Name:            "sat-legacy-direct-relay",
			RelayURL:        "https://" + server.Listener.Addr().String() + "/v1/relay",
			RelayCertSHA256: pin,
			DirectRelay:     true,
			SOCKS5Fallback:  false,
			Default:         true,
		}},
	}, nil)
	defer satLegacyApp.closeIdleConnections()
	legacyReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.Listener.Addr().String()+"/healthz", nil)
	legacyResp, err := satLegacyApp.defaultRelay.nextFastClient().Do(legacyReq)
	if err != nil || legacyResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy satellite direct relay failed: resp=%v err=%v", legacyResp, err)
	}
	legacyResp.Body.Close()
	if proxyHits.Load() != 6 {
		t.Fatalf("legacy satellite direct_relay=true should bypass SOCKS5: proxy=%d", proxyHits.Load())
	}
	if legacySnap := satLegacyApp.statsSnapshot(0); legacySnap["relay_dial"] != "direct" || legacySnap["overseas_direct_active"] != false {
		t.Fatalf("unexpected legacy satellite statsSnapshot: %+v", legacySnap)
	}
	if _, err := satLegacyApp.writeRouteOverride("proxy"); err != nil {
		t.Fatal(err)
	}
	legacyProxyReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.Listener.Addr().String()+"/healthz", nil)
	legacyProxyResp, err := satLegacyApp.defaultRelay.nextFastClient().Do(legacyProxyReq)
	if err != nil || legacyProxyResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy manual-proxy relay failed: resp=%v err=%v", legacyProxyResp, err)
	}
	legacyProxyResp.Body.Close()
	if proxyHits.Load() != 7 {
		t.Fatalf("manual-proxy must force SOCKS5 even on legacy direct_relay=true: proxy=%d", proxyHits.Load())
	}

	// 9. Switching route to proxy via handleRoute resets stale viaFallback=true -> relay_fallback_active=false.
	app.defaultRelay.viaFallback.Store(true)
	rec := httptest.NewRecorder()
	app.handleRoute(rec, httptest.NewRequest(http.MethodPost, "/route?set=proxy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /route?set=proxy status=%d", rec.Code)
	}
	fbSnap := app.statsSnapshot(0)
	if fbSnap["relay_dial"] != "socks5" || fbSnap["relay_fallback_active"] != false || app.defaultRelay.viaFallback.Load() {
		t.Fatalf("switching to proxy must clear viaFallback: %+v", fbSnap)
	}

	// 10. isDirectTLSFallbackError excludes pin mismatch, empty pin, and missing cert errors.
	for _, msg := range []string{
		"relay cert sha256 mismatch: got=a want=b",
		"relay_cert_sha256 is empty",
		"relay presented no certificate",
	} {
		if isDirectTLSFallbackError(errors.New(msg)) {
			t.Fatalf("must not treat %q as direct TLS fallback error", msg)
		}
	}
}

func TestHubConfigResolvesRelativeRoutePaths(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "profile-a")
	writeHintFile(t, filepath.Join(dataDir, "config.json"), []byte(`{
		"listen_addr": "127.0.0.1:28080",
		"admin_addr": "127.0.0.1:28081",
		"upstream_socks5": "127.0.0.1:10808",
		"override_path": "local/mode",
		"region_hint_path": "hints/region.json"
	}`))
	manifestPath := filepath.Join(dir, "hub.json")
	manifestJSON := fmt.Sprintf(`{"admin_addr":"127.0.0.1:28090","profiles":[{"name":"a","data_dir":%q}]}`, dataDir)
	writeHintFile(t, manifestPath, []byte(manifestJSON))

	cfg, err := loadHubConfig(manifestPath)
	if err != nil {
		t.Fatalf("loadHubConfig failed: %v", err)
	}
	if len(cfg.Profiles) != 1 || cfg.Profiles[0].LoadError != "" {
		t.Fatalf("unexpected profile load result: %+v", cfg.Profiles)
	}
	got := cfg.Profiles[0].Config
	wantOverride := filepath.Join(dataDir, "local", "mode")
	wantRouteOverride := filepath.Join(dataDir, "local", "route.override")
	wantHint := filepath.Join(dataDir, "hints", "region.json")
	if got.OverridePath != wantOverride {
		t.Fatalf("OverridePath=%q, want %q", got.OverridePath, wantOverride)
	}
	if got.RouteOverridePath != wantRouteOverride {
		t.Fatalf("RouteOverridePath=%q, want %q", got.RouteOverridePath, wantRouteOverride)
	}
	if got.RegionHintPath != wantHint {
		t.Fatalf("RegionHintPath=%q, want %q", got.RegionHintPath, wantHint)
	}
}
