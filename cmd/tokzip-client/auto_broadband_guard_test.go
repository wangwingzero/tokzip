package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/netdetect"
)

func TestNodeBoundRelayHealthSkippedOnMismatch(test *testing.T) {
	override := filepath.Join(test.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("auto"), 0o600); err != nil {
		test.Fatal(err)
	}
	var sgHits, pubHits atomic.Int64
	sgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sgHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"reqs":7}`))
	}))
	defer sgSrv.Close()
	pubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pubHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"reqs":9}`))
	}))
	defer pubSrv.Close()

	app := NewClientApp(Config{
		OverridePath:   override,
		UpstreamSOCKS5: "direct",
		AutoBroadband:  true,
		Relays: []RelayProfile{
			{
				Name:           "aws-sg",
				MatchHosts:     []string{"sg.example.test"},
				RelayURL:       sgSrv.URL + "/v1/relay",
				BroadbandDedup: true,
				NodeBound:      true,
			},
			{
				Name:           "pub-hk",
				MatchHosts:     []string{"hk.example.test"},
				RelayURL:       pubSrv.URL + "/v1/relay",
				BroadbandDedup: true,
				NodeBound:      false,
				Default:        true,
			},
		},
	}, nil)
	app.relays[0].fastClients = []*http.Client{sgSrv.Client()}
	app.relays[1].fastClients = []*http.Client{pubSrv.Client()}

	// Non-matching host: node-bound relay must be skipped (0 HTTP hits), non-node-bound relay still probed.
	app.setActiveProxyHost("other.example.test")
	res := app.relayHealth(test.Context())
	if len(res.Relays) != 2 {
		test.Fatalf("expected 2 relays, got %d", len(res.Relays))
	}
	sgItem, pubItem := res.Relays[0], res.Relays[1]
	if !sgItem.Skipped || sgItem.SkipReason != "node-mismatch" || sgItem.OK || sgItem.Error != "" {
		test.Fatalf("expected aws-sg skipped cleanly, got %+v", sgItem)
	}
	if len(sgItem.MatchHosts) != 1 || sgItem.MatchHosts[0] != "sg.example.test" {
		test.Fatalf("unexpected match_hosts: %+v", sgItem.MatchHosts)
	}
	if sgHits.Load() != 0 {
		test.Fatalf("expected 0 HTTP hits to skipped node-bound relay, got %d", sgHits.Load())
	}
	if !pubItem.OK || pubItem.Skipped || pubHits.Load() != 1 {
		test.Fatalf("expected non-node-bound relay probed OK once, got item=%+v hits=%d", pubItem, pubHits.Load())
	}

	// Matching host: node-bound relay IS contacted and reports OK.
	app.setActiveProxyHost("sg.example.test")
	resSG := app.relayHealth(test.Context())
	sgItem = resSG.Relays[0]
	if sgItem.Skipped || !sgItem.OK || sgHits.Load() != 1 {
		test.Fatalf("expected aws-sg probed OK on matching host, got item=%+v hits=%d", sgItem, sgHits.Load())
	}
}

func TestAutoBroadbandGuardHysteresisAndScope(test *testing.T) {
	override := filepath.Join(test.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("auto"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:   override,
		UpstreamSOCKS5: "direct",
		AutoBroadband:  true,
		Relays: []RelayProfile{
			{
				Name:           "aws-sg",
				MatchHosts:     []string{"sg.example.test"},
				RelayURL:       "https://sg.example.test/v1/relay",
				BroadbandDedup: true,
				NodeBound:      true,
			},
			{
				Name:           "hk-cn2",
				MatchHosts:     []string{"hk.example.test"},
				RelayURL:       "https://hk.example.test/v1/relay",
				BroadbandDedup: true,
				Default:        true,
			},
		},
	}, nil)
	hkRelay := app.relays[1]
	app.setActiveProxyHost("other.example.test")
	autoBypass := netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeBypass}
	now := time.Now()

	// Probes at 1850ms are well below the 5000ms degrade threshold and must NOT degrade.
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 1850}, now)
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 1850}, now.Add(time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBroadbandDedup || r != hkRelay {
		test.Fatalf("1850ms probes should not degrade, got %s/%v", m, r)
	}

	// 1 slow probe (5200ms): no flapping yet.
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 5200}, now.Add(2*time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBroadbandDedup || r != hkRelay {
		test.Fatalf("1st slow probe should not degrade, got %s/%v", m, r)
	}

	// 2nd consecutive slow probe (5300ms): auto-bypass engages.
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 5300}, now.Add(3*time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBypass || r != nil {
		test.Fatalf("2nd slow probe should degrade to bypass, got %s/%v", m, r)
	}
	if suppressed, reason, latency := app.autoBroadbandSuppressed(now.Add(3 * time.Second)); !suppressed || !strings.Contains(reason, "5300ms") || latency != 5300 {
		test.Fatalf("unexpected degraded guard state: suppressed=%v reason=%q latency=%d", suppressed, reason, latency)
	}
	snap := app.statsSnapshot(0)
	if app.isAutoBroadbandCandidate(app.detector.Status()) {
		if snap["auto_broadband_degraded"] != true || !strings.Contains(snap["auto_broadband_reason"].(string), "5300ms") {
			test.Fatalf("unexpected degraded statsSnapshot: %+v", snap)
		}
	} else if snap["auto_broadband_degraded"] != false {
		test.Fatalf("non-bypass host should not report auto_broadband_degraded=true: %+v", snap)
	}

	// Deadband probe (4000ms, between 3000ms recover and 5000ms degrade): keep degraded state unchanged.
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 4000}, now.Add(4*time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBypass || r != nil {
		test.Fatalf("deadband probe should stay degraded, got %s/%v", m, r)
	}

	// 1 fast probe (2500ms <= 3000ms): do not recover yet.
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 2500}, now.Add(5*time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBypass || r != nil {
		test.Fatalf("1st fast probe should not recover yet, got %s/%v", m, r)
	}

	// 2nd consecutive fast probe (2800ms <= 3000ms): auto-recover back to broadband-dedup.
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: true, LatencyMs: 2800}, now.Add(6*time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBroadbandDedup || r != hkRelay {
		test.Fatalf("2nd fast probe should recover, got %s/%v", m, r)
	}
	if suppressed, reason, _ := app.autoBroadbandSuppressed(now.Add(6 * time.Second)); suppressed || reason != "" {
		test.Fatalf("expected cleared degraded state after recovery, got suppressed=%v reason=%q", suppressed, reason)
	}
	snap = app.statsSnapshot(0)
	if snap["auto_broadband_degraded"] != false || snap["auto_broadband_reason"] != "" {
		test.Fatalf("expected cleared degraded stats after recovery, got %+v", snap)
	}

	// 2 consecutive failed (ok=false) probes also degrade.
	tFail := now.Add(10 * time.Second)
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: false, Error: "timeout"}, tFail)
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBroadbandDedup || r != hkRelay {
		test.Fatalf("1st failed probe should not degrade, got %s/%v", m, r)
	}
	app.observeAutoBroadbandHealth(hkRelay, RelayHealthItem{Name: "hk-cn2", OK: false, Error: "timeout"}, tFail.Add(time.Second))
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBypass || r != nil {
		test.Fatalf("2nd failed probe should degrade, got %s/%v", m, r)
	}

	// While degraded: satellite, metered, manual broadband-dedup, and matched node are NEVER suppressed.
	for _, tc := range []struct {
		name string
		host string
		st   netdetect.Status
		mode netdetect.Mode
		want string
	}{
		{"satellite", "other.example.test", netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeSatellite}, netdetect.ModeSatellite, "hk-cn2"},
		{"metered", "other.example.test", netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeMetered}, netdetect.ModeMetered, "hk-cn2"},
		{"manual broadband-dedup", "other.example.test", netdetect.Status{Override: "broadband-dedup", EffectiveMode: netdetect.ModeBroadbandDedup}, netdetect.ModeBroadbandDedup, "hk-cn2"},
		{"matched node", "sg.example.test", autoBypass, netdetect.ModeBroadbandDedup, "aws-sg"},
	} {
		app.setActiveProxyHost(tc.host)
		m, r := app.selectRoute(tc.st)
		if m != tc.mode || r == nil || r.profile.Name != tc.want {
			test.Fatalf("%s: expected %s/%s while degraded, got %s/%v", tc.name, tc.mode, tc.want, m, r)
		}
		if err := app.detector.SetOverride(tc.st.Override); err != nil {
			test.Fatal(err)
		}
		// Ensure statsSnapshot does not leak auto_broadband_degraded for matched node / manual override.
		if tc.name == "matched node" || tc.name == "manual broadband-dedup" {
			s := app.statsSnapshot(0)
			if s["auto_broadband_degraded"] != false {
				test.Fatalf("%s: statsSnapshot leaked auto_broadband_degraded=true: %+v", tc.name, s)
			}
		}
	}

	// Reset host/override and verify TTL expiry auto-clears degraded state.
	app.setActiveProxyHost("other.example.test")
	if err := app.detector.SetOverride("auto"); err != nil {
		test.Fatal(err)
	}
	if suppressed, _, _ := app.autoBroadbandSuppressed(tFail.Add(time.Second + AutoBroadbandDegradeTTL + time.Second)); suppressed {
		test.Fatal("expected TTL expiry to auto-clear degraded state")
	}
	if m, r := app.selectRoute(autoBypass); m != netdetect.ModeBroadbandDedup || r != hkRelay {
		test.Fatalf("expected broadband-dedup after TTL expiry, got %s/%v", m, r)
	}
}
