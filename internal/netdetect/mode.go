package netdetect

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Mode string

const (
	ModeSatellite         Mode = "satellite"
	ModeSatelliteLossless Mode = "satellite-lossless"
	ModeMetered           Mode = "metered"
	ModeBroadbandDedup    Mode = "broadband-dedup"
	ModeBypass            Mode = "bypass"
	defaultRTO                 = 1000
	unknownCost                = "Unknown"
	probeTimeout               = 4 * time.Second
	fixedCostGrace             = 20 * time.Second
	validCostGrace             = 30 * time.Second
	sharedProbeCacheTTL        = 5 * time.Second
)

type Status struct {
	EffectiveMode Mode   `json:"effective_mode"`
	Override      string `json:"override"`
	InitialRTO    int    `json:"initial_rto_ms"`
	WlanCost      string `json:"wlan_cost"`
	SSID          string `json:"ssid,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

type Detector struct {
	overridePath     string
	netsh            netshCommand
	useSharedCache   bool
	mu               sync.RWMutex
	generation       uint64
	status           Status
	fixedUntil       time.Time
	fixedProfile     string
	lastValidCost    string
	lastValidProfile string
	lastValidSSID    string
	lastValidAt      time.Time
}

type probeResult struct {
	rto          int
	cost         string
	profile      string
	ssid         string
	costTimedOut bool
	fetchedAt    time.Time
}

type probeCache struct {
	mu    sync.Mutex
	ttl   time.Duration
	entry *probeResult
	now   func() time.Time
}

var sharedProbeCache = &probeCache{
	ttl: sharedProbeCacheTTL,
	now: time.Now,
}

func (c *probeCache) get(ctx context.Context, probe func(context.Context) probeResult) probeResult {
	return c.fetch(ctx, false, probe)
}

func (c *probeCache) refresh(ctx context.Context, probe func(context.Context) probeResult) probeResult {
	return c.fetch(ctx, true, probe)
}

func (c *probeCache) fetch(ctx context.Context, bypassCache bool, probe func(context.Context) probeResult) probeResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !bypassCache && c.entry != nil && now.Sub(c.entry.fetchedAt) < c.ttl {
		return *c.entry
	}
	res := probe(ctx)
	res.fetchedAt = c.now()
	c.entry = &res
	return res
}

var osNetsh netshCommand = runNetsh

type netshCommand func(context.Context, ...string) ([]byte, error)

func DefaultOverridePath() string {
	la := os.Getenv("LOCALAPPDATA")
	if la == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "mode.override"
		}
		la = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(la, "tokzip", "mode.override")
}

func NewDetector(overridePath string) *Detector {
	if overridePath == "" {
		overridePath = DefaultOverridePath()
	}
	detector := &Detector{overridePath: overridePath}
	if runtime.GOOS == "windows" {
		detector.useSharedCache = true
	}
	detector.Refresh()
	return detector
}

func (d *Detector) Start(stop <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				d.Refresh()
			}
		}
	}()
}

func (d *Detector) Status() Status {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.status
}

func normalizeOverride(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(value, "\ufeff")))
	switch value {
	case "", "auto":
		return "auto", true
	case "satellite", "satellite-lossless", "metered", "broadband-dedup", "bypass":
		return value, true
	default:
		return "auto", false
	}
}

func (detector *Detector) SetOverride(value string) error {
	override, valid := normalizeOverride(value)
	if !valid {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(filepath.Dir(detector.overridePath), 0o755); err != nil {
		return err
	}
	return detector.update(override)
}

func (detector *Detector) Refresh() {
	_ = detector.update("")
}

func (detector *Detector) effectiveCost(cost, profile string, now time.Time) string {
	if cost == "Fixed" {
		detector.fixedUntil = now.Add(fixedCostGrace)
		detector.fixedProfile = profile
		return cost
	}
	if cost == "" || strings.EqualFold(cost, unknownCost) || cost == "未知" {
		if now.Before(detector.fixedUntil) && (profile == "" || profile == detector.fixedProfile) {
			return "Fixed"
		}
		cost = unknownCost
	}
	detector.fixedUntil = time.Time{}
	detector.fixedProfile = ""
	return cost
}

func (detector *Detector) clearLastValid() {
	detector.lastValidCost = ""
	detector.lastValidProfile = ""
	detector.lastValidSSID = ""
	detector.lastValidAt = time.Time{}
}

func (detector *Detector) resolveCostAndSSID(rawCost, profile, ssid string, costTimedOut bool, now time.Time) (string, string) {
	effectiveSSID := ssid
	if effectiveSSID == "" {
		effectiveSSID = profile
	}
	if costTimedOut {
		if profile != "" && !strings.EqualFold(profile, detector.lastValidProfile) {
			detector.clearLastValid()
			return detector.effectiveCost(rawCost, profile, now), effectiveSSID
		}
		if detector.lastValidCost != "" && detector.lastValidCost != unknownCost && now.Sub(detector.lastValidAt) < validCostGrace {
			if effectiveSSID == "" {
				effectiveSSID = detector.lastValidSSID
				if effectiveSSID == "" {
					effectiveSSID = detector.lastValidProfile
				}
			}
			return detector.lastValidCost, effectiveSSID
		}
		return detector.effectiveCost(rawCost, profile, now), effectiveSSID
	}
	if rawCost == "" || strings.EqualFold(rawCost, unknownCost) || rawCost == "未知" {
		cost := detector.effectiveCost(rawCost, profile, now)
		if cost == unknownCost {
			detector.clearLastValid()
		}
		return cost, effectiveSSID
	}
	cost := detector.effectiveCost(rawCost, profile, now)
	detector.lastValidCost = cost
	detector.lastValidProfile = profile
	detector.lastValidSSID = effectiveSSID
	detector.lastValidAt = now
	return cost, effectiveSSID
}

func (detector *Detector) runProbe(ctx context.Context, bypassCache bool) probeResult {
	if detector.useSharedCache && detector.netsh == nil {
		return sharedProbeCache.fetch(ctx, bypassCache, func(ctx context.Context) probeResult {
			rto, cost, profile, ssid, costTimedOut := probeWindowsNetState(ctx, osNetsh)
			return probeResult{
				rto:          rto,
				cost:         cost,
				profile:      profile,
				ssid:         ssid,
				costTimedOut: costTimedOut,
			}
		})
	}
	rto, cost, profile, ssid, costTimedOut := probeWindowsNetState(ctx, detector.netsh)
	return probeResult{
		rto:          rto,
		cost:         cost,
		profile:      profile,
		ssid:         ssid,
		costTimedOut: costTimedOut,
	}
}

func (detector *Detector) update(override string) error {
	detector.mu.Lock()
	explicitAuto := override == "auto"
	if override == "" {
		data, err := os.ReadFile(detector.overridePath)
		if err != nil && !os.IsNotExist(err) && detector.status.Override != "" {
			detector.mu.Unlock()
			return err
		}
		override, _ = normalizeOverride(string(data))
	} else if err := os.WriteFile(detector.overridePath, []byte(override+"\n"), 0o644); err != nil {
		detector.mu.Unlock()
		return err
	}
	detector.generation++
	rto, cost, ssid := detector.status.InitialRTO, detector.status.WlanCost, detector.status.SSID
	effective := Mode(override)
	if override == "auto" {
		generation := detector.generation
		detector.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		res := detector.runProbe(ctx, explicitAuto)
		cancel()
		detector.mu.Lock()
		if detector.generation != generation {
			detector.mu.Unlock()
			return nil
		}
		rto = res.rto
		cost, ssid = detector.resolveCostAndSSID(res.cost, res.profile, res.ssid, res.costTimedOut, time.Now())
		switch {
		case rto >= 1500:
			effective = ModeSatellite
		case cost == "Fixed":
			effective = ModeMetered
		default:
			effective = ModeBypass
		}
	} else {
		rto, cost, ssid = defaultRTO, unknownCost, ""
		detector.clearLastValid()
		detector.fixedUntil = time.Time{}
		detector.fixedProfile = ""
	}
	detector.status = Status{
		EffectiveMode: effective,
		Override:      override,
		InitialRTO:    rto,
		WlanCost:      cost,
		SSID:          ssid,
		UpdatedAt:     time.Now().Format(time.RFC3339),
	}
	detector.mu.Unlock()
	return nil
}

var (
	rtoRe     = regexp.MustCompile(`(?i)(?:Initial\s*RTO|RTO)\s*[:：]\s*(\d+)`)
	profileRe = regexp.MustCompile(`(?im)^[ \t]*(?:Profile|配置文件)[ \t]*[:：][ \t]*([^\r\n]+)`)
	ssidRe    = regexp.MustCompile(`(?im)^[ \t]*SSID[ \t]*[:：][ \t]*([^\r\n]+)`)
	costRe    = regexp.MustCompile(`(?im)^[ \t]*(?:Cost|成本|费用|计费)[ \t]*[:：][ \t]*(\S+)`)
)

func runNetsh(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "netsh", args...)
	cmd.WaitDelay = 200 * time.Millisecond
	hideCmdWindow(cmd)
	return cmd.CombinedOutput()
}

func probeWindowsNetState(ctx context.Context, netsh netshCommand) (rto int, cost, profileName, ssidName string, costTimedOut bool) {
	rto, cost = defaultRTO, unknownCost
	if netsh == nil {
		return rto, cost, "", "", false
	}

	if out, err := netsh(ctx, "int", "tcp", "show", "global"); err == nil {
		if match := rtoRe.FindSubmatch(out); len(match) == 2 {
			if parsed, err := strconv.Atoi(string(match[1])); err == nil {
				rto = parsed
			}
		}
	}

	if ctx.Err() != nil {
		return rto, cost, "", "", true
	}
	interfaces, err := netsh(ctx, "wlan", "show", "interfaces")
	if err != nil || ctx.Err() != nil {
		return rto, cost, "", "", true
	}
	if match := profileRe.FindSubmatch(interfaces); len(match) == 2 {
		profileName = strings.TrimSpace(string(match[1]))
	}
	if match := ssidRe.FindSubmatch(interfaces); len(match) == 2 {
		ssidName = strings.TrimSpace(string(match[1]))
	}
	lookupName := profileName
	if lookupName == "" {
		lookupName = ssidName
		profileName = ssidName
	}
	if ssidName == "" {
		ssidName = profileName
	}
	if lookupName == "" {
		return rto, cost, "", "", false
	}
	output, err := netsh(ctx, "wlan", "show", "profile", "name="+lookupName)
	if err != nil {
		return rto, cost, profileName, ssidName, true
	}
	if match := costRe.FindSubmatch(output); len(match) == 2 {
		cost = string(match[1])
		switch strings.ToLower(cost) {
		case "fixed", "固定":
			cost = "Fixed"
		case "unrestricted", "无限制":
			cost = "Unrestricted"
		}
	}
	return rto, cost, profileName, ssidName, false
}
