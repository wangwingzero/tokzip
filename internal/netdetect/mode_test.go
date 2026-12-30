package netdetect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAutomaticNetworkMode(test *testing.T) {
	for _, sample := range []struct {
		name, tcp, profile string
		wantMode           Mode
		wantCost           string
	}{
		{"fixed", "Initial RTO : 1499", "    Cost : fIxEd", ModeMetered, "Fixed"},
		{"chinese cost", "初始 RTO : 1000", "成本：固定", ModeMetered, "Fixed"},
		{"chinese fees", "RTO : 1000", "费用 : 固定", ModeMetered, "Fixed"},
		{"satellite wins", "初始 RTO : 1500", "计费 : 固定", ModeSatellite, "Fixed"},
		{"unrestricted", "RTO: 1000", "Cost : Unrestricted", ModeBypass, "Unrestricted"},
		{"unknown", "", "", ModeBypass, "Unknown"},
		{"not a fixed cost", "", "Cost : NotFixed", ModeBypass, "NotFixed"},
		{"variable", "", "Cost : Variable", ModeBypass, "Variable"},
	} {
		test.Run(sample.name, func(test *testing.T) {
			detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
			detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
				switch strings.Join(args, " ") {
				case "int tcp show global":
					return []byte(sample.tcp), nil
				case "wlan show interfaces":
					return []byte("BSSID : 00:00:00:00:00:01\r\nSSID : Example Network\r\n"), nil
				case "wlan show profile name=Example Network":
					return []byte(sample.profile), nil
				default:
					test.Fatalf("unexpected probe: %v", args)
					return nil, os.ErrInvalid
				}
			}
			detector.Refresh()
			status := detector.Status()
			if status.Override != "auto" || status.EffectiveMode != sample.wantMode || status.WlanCost != sample.wantCost {
				test.Fatalf("unexpected automatic mode: %+v", status)
			}
		})
	}
}

func TestAutomaticModeAfterTransientCostFailure(test *testing.T) {
	detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
	for _, sample := range []struct {
		name, profile, cost, tcp string
		wantMode                 Mode
		wantCost                 string
	}{
		{"hotspot", "Hotspot", "Fixed", "1000", ModeMetered, "Fixed"},
		{"interface timeout", "", "", "", ModeMetered, "Fixed"},
		{"profile timeout", "Hotspot", "", "1000", ModeMetered, "Fixed"},
		{"unknown cost", "Hotspot", "Unknown", "1000", ModeMetered, "Fixed"},
		{"satellite wins", "Hotspot", "Fixed", "2000", ModeSatellite, "Fixed"},
		{"satellite not inherited", "Hotspot", "Unknown", "", ModeMetered, "Fixed"},
		{"unrestricted", "Hotspot", "Unrestricted", "1000", ModeBypass, "Unrestricted"},
		{"unrestricted clears grace", "Hotspot", "Unknown", "1000", ModeBypass, "Unknown"},
		{"hotspot again", "Hotspot", "Fixed", "1000", ModeMetered, "Fixed"},
		{"different profile", "Office", "", "1000", ModeBypass, "Unknown"},
		{"change clears grace", "", "", "", ModeBypass, "Unknown"},
	} {
		detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "int tcp show global":
				return []byte("RTO: " + sample.tcp), nil
			case "wlan show interfaces":
				if sample.profile != "" {
					return []byte("Profile: " + sample.profile), nil
				}
			case "wlan show profile name=" + sample.profile:
				if sample.cost != "" {
					return []byte("Cost: " + sample.cost), nil
				}
			}
			return nil, context.DeadlineExceeded
		}
		detector.Refresh()
		if status := detector.Status(); status.EffectiveMode != sample.wantMode || status.WlanCost != sample.wantCost {
			test.Errorf("%s: got %+v, want %s/%s", sample.name, status, sample.wantMode, sample.wantCost)
		}
	}
}

func TestFixedCostGraceExpiresFromLastSuccess(test *testing.T) {
	var detector Detector
	start := time.Now()
	for _, sample := range []struct {
		seconds    time.Duration
		cost, want string
	}{
		{0, "Fixed", "Fixed"},
		{5, "", "Fixed"},
		{15, "Unknown", "Fixed"},
		{20, "Unknown", "Unknown"},
		{25, "Fixed", "Fixed"},
		{35, "Fixed", "Fixed"},
		{45, "Unknown", "Fixed"},
		{55, "", "Unknown"},
	} {
		got := detector.effectiveCost(sample.cost, "Hotspot", start.Add(sample.seconds*time.Second))
		if got != sample.want {
			test.Errorf("at %d seconds got %q, want %q", sample.seconds, got, sample.want)
		}
	}
}

func TestManualOverrideSupersedesInFlightProbe(test *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var probes atomic.Int32
	detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
	detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "int" && probes.Add(1) == 1 {
			close(started)
			<-release
			return []byte("Initial RTO : 2000"), nil
		}
		return nil, nil
	}
	go func() {
		detector.Refresh()
		close(finished)
	}()
	<-started
	switched := make(chan error, 1)
	go func() { switched <- detector.SetOverride("bypass") }()
	select {
	case err := <-switched:
		if err != nil {
			test.Error(err)
		}
	case <-time.After(time.Second):
		test.Error("switching to bypass waited for the previous probe")
	}
	close(release)
	<-finished
	if status := detector.Status(); status.Override != "bypass" || status.EffectiveMode != ModeBypass {
		test.Errorf("old probe overwrote manual choice: %+v", status)
	}
	if probes.Load() != 1 {
		test.Errorf("manual switch started a probe; total probes: %d", probes.Load())
	}
}

func TestManualModesPersistWithoutProbing(test *testing.T) {
	path := filepath.Join(test.TempDir(), "mode.override")
	detector := &Detector{overridePath: path, netsh: func(ctx context.Context, args ...string) ([]byte, error) {
		test.Fatal("manual mode must not invoke netsh")
		return nil, os.ErrInvalid
	}}
	for _, mode := range []Mode{ModeMetered, ModeSatellite, ModeSatelliteLossless, ModeBroadbandDedup, ModeBypass} {
		if err := detector.SetOverride("  " + strings.ToUpper(string(mode)) + "\n"); err != nil {
			test.Fatal(err)
		}
		if status := detector.Status(); status.EffectiveMode != mode || status.Override != string(mode) {
			test.Errorf("mode %q did not take effect: %+v", mode, status)
		}
		reloaded := &Detector{overridePath: path, netsh: detector.netsh}
		reloaded.Refresh()
		if reloaded.Status().EffectiveMode != mode {
			test.Errorf("mode %q not restored from file", mode)
		}
	}
	if err := detector.SetOverride("invalid"); err == nil || detector.Status().Override != "bypass" {
		test.Error("invalid override should not change the prior mode")
	}
}

func TestAutomaticProbeHasSharedDeadline(test *testing.T) {
	var deadline time.Time
	detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
	detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
		limit, bounded := ctx.Deadline()
		if !bounded || time.Until(limit) > 5*time.Second || (!deadline.IsZero() && !deadline.Equal(limit)) {
			test.Fatalf("probe commands do not share a bounded deadline: %v", limit)
		}
		deadline = limit
		return nil, os.ErrNotExist
	}
	if err := detector.SetOverride("auto"); err != nil {
		test.Fatal(err)
	}
	if deadline.IsZero() || detector.Status().EffectiveMode != ModeBypass {
		test.Fatal("failed network probe should leave auto mode in bypass")
	}
	detector.netsh = nil
	detector.Refresh()
	if status := detector.Status(); status.EffectiveMode != ModeBypass || status.InitialRTO != 1000 || status.WlanCost != "Unknown" {
		test.Errorf("non-Windows fallback: %+v", status)
	}
}

func TestWindowsProfileNameAndFullWidthSeparator(test *testing.T) {
	for _, interfaces := range []string{"SSID : Example\r\nProfile : Office", "SSID：Example\r\n配置文件：Office"} {
		detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
		detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "wlan show interfaces":
				return []byte(interfaces), nil
			case "wlan show profile name=Office":
				return []byte("Cost : Fixed"), nil
			}
			return nil, os.ErrNotExist
		}
		detector.Refresh()
		if status := detector.Status(); status.EffectiveMode != ModeMetered {
			test.Errorf("profile was not detected for %q: %+v", interfaces, status)
		}
	}
}

func TestSSIDExtractionAndFallback(test *testing.T) {
	for _, sample := range []struct {
		name       string
		interfaces string
		profileCmd string
		wantSSID   string
	}{
		{"distinct ssid and profile", "SSID : MyWiFi-5G\r\nProfile : HomeProfile", "wlan show profile name=HomeProfile", "MyWiFi-5G"},
		{"fallback to profile", "Profile : OfficeProfile", "wlan show profile name=OfficeProfile", "OfficeProfile"},
		{"ssid only", "SSID : GuestNet", "wlan show profile name=GuestNet", "GuestNet"},
	} {
		test.Run(sample.name, func(test *testing.T) {
			detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
			detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
				switch strings.Join(args, " ") {
				case "int tcp show global":
					return []byte("Initial RTO : 1000"), nil
				case "wlan show interfaces":
					return []byte(sample.interfaces), nil
				case sample.profileCmd:
					return []byte("Cost : Unrestricted"), nil
				default:
					test.Fatalf("unexpected probe: %v", args)
					return nil, os.ErrInvalid
				}
			}
			detector.Refresh()
			if status := detector.Status(); status.SSID != sample.wantSSID || status.WlanCost != "Unrestricted" {
				test.Fatalf("got %+v, want ssid=%q cost=Unrestricted", status, sample.wantSSID)
			}
		})
	}
}

func TestValidCostTimeoutGrace(test *testing.T) {
	var detector Detector
	start := time.Now()

	// Seed Unrestricted on HomeProfile / MyWiFi.
	cost, ssid := detector.resolveCostAndSSID("Unrestricted", "HomeProfile", "MyWiFi", false, start)
	if cost != "Unrestricted" || ssid != "MyWiFi" {
		test.Fatalf("seed: got %q/%q, want Unrestricted/MyWiFi", cost, ssid)
	}
	// Interface timeout at +10s retains Unrestricted and SSID.
	cost, ssid = detector.resolveCostAndSSID(unknownCost, "", "", true, start.Add(10*time.Second))
	if cost != "Unrestricted" || ssid != "MyWiFi" {
		test.Fatalf("interface timeout +10s: got %q/%q, want Unrestricted/MyWiFi", cost, ssid)
	}
	// Profile timeout on same profile at +29s retains Unrestricted and SSID.
	cost, ssid = detector.resolveCostAndSSID(unknownCost, "homeprofile", "MyWiFi", true, start.Add(29*time.Second))
	if cost != "Unrestricted" || ssid != "MyWiFi" {
		test.Fatalf("profile timeout +29s: got %q/%q, want Unrestricted/MyWiFi", cost, ssid)
	}
	// Expires at +30s (does not extend from timeouts).
	cost, ssid = detector.resolveCostAndSSID(unknownCost, "", "", true, start.Add(30*time.Second))
	if cost != unknownCost || ssid != "" {
		test.Fatalf("timeout +30s: got %q/%q, want Unknown/empty", cost, ssid)
	}

	// Re-seed and confirm profile change clears grace immediately.
	detector.resolveCostAndSSID("Unrestricted", "HomeProfile", "MyWiFi", false, start.Add(40*time.Second))
	cost, ssid = detector.resolveCostAndSSID(unknownCost, "OfficeProfile", "OfficeWiFi", true, start.Add(45*time.Second))
	if cost != unknownCost || ssid != "OfficeWiFi" {
		test.Fatalf("profile change: got %q/%q, want Unknown/OfficeWiFi", cost, ssid)
	}
	cost, _ = detector.resolveCostAndSSID(unknownCost, "", "", true, start.Add(46*time.Second))
	if cost != unknownCost {
		test.Fatalf("after profile change timeout: got %q, want Unknown", cost)
	}

	// Re-seed and confirm explicit Cost: Unknown clears grace immediately.
	detector.resolveCostAndSSID("Unrestricted", "HomeProfile", "MyWiFi", false, start.Add(60*time.Second))
	cost, ssid = detector.resolveCostAndSSID(unknownCost, "HomeProfile", "MyWiFi", false, start.Add(65*time.Second))
	if cost != unknownCost || ssid != "MyWiFi" {
		test.Fatalf("explicit unknown: got %q/%q, want Unknown/MyWiFi", cost, ssid)
	}
	cost, _ = detector.resolveCostAndSSID(unknownCost, "", "", true, start.Add(66*time.Second))
	if cost != unknownCost {
		test.Fatalf("after explicit unknown timeout: got %q, want Unknown", cost)
	}
}

func TestSharedProbeCacheDeduplicatesAndExpires(test *testing.T) {
	now := time.Now()
	var mu sync.Mutex
	currentTime := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	cache := &probeCache{ttl: 5 * time.Second, now: currentTime}
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	probe := func(ctx context.Context) probeResult {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
		}
		return probeResult{rto: 1000 + int(n), cost: "Unrestricted", ssid: "TestNet"}
	}

	var wg sync.WaitGroup
	results := make([]probeResult, 3)
	wg.Add(2)
	go func() {
		defer wg.Done()
		results[0] = cache.get(context.Background(), probe)
	}()
	<-started
	go func() {
		defer wg.Done()
		results[1] = cache.get(context.Background(), probe)
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		test.Fatalf("concurrent calls ran probe %d times, want 1", calls.Load())
	}
	if results[0].rto != 1001 || results[1].rto != 1001 {
		test.Fatalf("unexpected concurrent results: %+v, %+v", results[0], results[1])
	}

	// Back-to-back call within TTL hits cache.
	advance(4 * time.Second)
	results[2] = cache.get(context.Background(), probe)
	if calls.Load() != 1 || results[2].rto != 1001 {
		test.Fatalf("within TTL: calls=%d res=%+v, want calls=1 rto=1001", calls.Load(), results[2])
	}

	// After TTL expires, probe runs again.
	advance(1 * time.Second)
	refreshed := cache.get(context.Background(), probe)
	if calls.Load() != 2 || refreshed.rto != 1002 {
		test.Fatalf("after TTL: calls=%d res=%+v, want calls=2 rto=1002", calls.Load(), refreshed)
	}
}

func TestManualOverrideClearsStaleAutoState(test *testing.T) {
	detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override")}
	detector.netsh = func(ctx context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "int tcp show global":
			return []byte("Initial RTO : 2000"), nil
		case "wlan show interfaces":
			return []byte("SSID : Hotel-TAS\r\nProfile : Hotel-TAS"), nil
		case "wlan show profile name=Hotel-TAS":
			return []byte("Cost : Fixed"), nil
		default:
			test.Fatalf("unexpected probe: %v", args)
			return nil, os.ErrInvalid
		}
	}
	detector.Refresh()
	if st := detector.Status(); st.EffectiveMode != ModeSatellite || st.SSID != "Hotel-TAS" || st.InitialRTO != 2000 || st.WlanCost != "Fixed" {
		test.Fatalf("initial auto status unexpected: %+v", st)
	}
	if err := detector.SetOverride("broadband-dedup"); err != nil {
		test.Fatal(err)
	}
	st := detector.Status()
	if st.EffectiveMode != ModeBroadbandDedup || st.SSID != "" || st.InitialRTO != defaultRTO || st.WlanCost != unknownCost {
		test.Fatalf("manual override kept stale auto fields: %+v", st)
	}
	if !detector.fixedUntil.IsZero() || detector.fixedProfile != "" || detector.lastValidCost != "" || detector.lastValidProfile != "" || detector.lastValidSSID != "" || !detector.lastValidAt.IsZero() {
		test.Fatalf("manual override did not clear grace state: fixedUntil=%v lastValidCost=%q", detector.fixedUntil, detector.lastValidCost)
	}
}

func TestSetOverrideAutoBypassesSharedCache(test *testing.T) {
	origNetsh := osNetsh
	sharedProbeCache.mu.Lock()
	origEntry := sharedProbeCache.entry
	origNow := sharedProbeCache.now
	now := time.Now()
	sharedProbeCache.now = func() time.Time { return now }
	sharedProbeCache.entry = &probeResult{
		rto:       1000,
		cost:      "Unrestricted",
		profile:   "OldNet",
		ssid:      "OldNet",
		fetchedAt: now,
	}
	sharedProbeCache.mu.Unlock()

	test.Cleanup(func() {
		osNetsh = origNetsh
		sharedProbeCache.mu.Lock()
		sharedProbeCache.entry = origEntry
		sharedProbeCache.now = origNow
		sharedProbeCache.mu.Unlock()
	})

	var calls atomic.Int32
	osNetsh = func(ctx context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "int tcp show global":
			calls.Add(1)
			return []byte("Initial RTO : 3000"), nil
		case "wlan show interfaces":
			return []byte("SSID : CEAIR-WIFI\r\nProfile : CEAIR-WIFI"), nil
		case "wlan show profile name=CEAIR-WIFI":
			return []byte("Cost : Fixed"), nil
		default:
			test.Fatalf("unexpected probe: %v", args)
			return nil, os.ErrInvalid
		}
	}

	detector := &Detector{overridePath: filepath.Join(test.TempDir(), "mode.override"), useSharedCache: true}
	// Polling Refresh() hits warm cache.
	detector.Refresh()
	if calls.Load() != 0 || detector.Status().SSID != "OldNet" || detector.Status().InitialRTO != 1000 {
		test.Fatalf("expected Refresh to hit cache: calls=%d status=%+v", calls.Load(), detector.Status())
	}

	// Explicit SetOverride("auto") bypasses and refreshes the cache immediately.
	if err := detector.SetOverride("auto"); err != nil {
		test.Fatal(err)
	}
	if calls.Load() != 1 || detector.Status().EffectiveMode != ModeSatellite || detector.Status().SSID != "CEAIR-WIFI" || detector.Status().InitialRTO != 3000 {
		test.Fatalf("expected SetOverride(auto) to bypass cache: calls=%d status=%+v", calls.Load(), detector.Status())
	}

	// Subsequent polling Refresh() reuses the refreshed cache entry.
	detector.Refresh()
	if calls.Load() != 1 || detector.Status().SSID != "CEAIR-WIFI" {
		test.Fatalf("expected Refresh after SetOverride(auto) to reuse refreshed cache: calls=%d status=%+v", calls.Load(), detector.Status())
	}
}
