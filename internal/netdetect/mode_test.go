package netdetect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
