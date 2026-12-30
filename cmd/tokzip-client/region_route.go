package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wangwingzero/tokzip/internal/netdetect"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

const (
	regionHintTTL        = 24 * time.Hour
	regionHintFutureSkew = 5 * time.Minute
	statCacheSettleAge   = 2 * time.Second
)

var blockedDirectRegions = map[string]bool{
	"":         true,
	"CN":       true,
	"HK":       true,
	"MO":       true,
	"RU":       true,
	"BY":       true,
	"KP":       true,
	"IR":       true,
	"SY":       true,
	"CU":       true,
	"INFLIGHT": true,
	"OVERSEAS": true,
	"UNKNOWN":  true,
}

type RegionHint struct {
	Loc        string `json:"loc"`
	SSID       string `json:"ssid"`
	IsOverseas bool   `json:"is_overseas"`
	Reason     string `json:"reason"`
	UpdatedAt  string `json:"updated_at"`
	Source     string `json:"source"`
}

type RouteState struct {
	Override   string `json:"override"`
	Active     bool   `json:"active"`
	Region     string `json:"region,omitempty"`
	Reason     string `json:"reason"`
	SSID       string `json:"ssid,omitempty"`
	HintSSID   string `json:"hint_ssid,omitempty"`
	HintAgeSec int64  `json:"hint_age_sec,omitempty"`
}

type regionHintCache struct {
	path    string
	exists  bool
	valid   bool
	info    os.FileInfo
	modTime time.Time
	size    int64
	hint    RegionHint
	updated time.Time
}

type routeOverrideCache struct {
	path    string
	exists  bool
	info    os.FileInfo
	modTime time.Time
	size    int64
	value   string
}

func defaultRegionHintPath() string {
	la := os.Getenv("LOCALAPPDATA")
	if la == "" {
		home, _ := os.UserHomeDir()
		la = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(la, "tokzip-hub", "network-region.json")
}

func defaultRouteOverridePath(modeOverridePath string) string {
	if p := strings.TrimSpace(modeOverridePath); p != "" {
		return filepath.Join(filepath.Dir(p), "route.override")
	}
	return filepath.Join(defaultDataDir(), "route.override")
}

func (a *ClientApp) regionHintPath() string {
	if p := strings.TrimSpace(a.cfg.RegionHintPath); p != "" {
		return p
	}
	return defaultRegionHintPath()
}

func (a *ClientApp) routeOverridePath() string {
	if p := strings.TrimSpace(a.cfg.RouteOverridePath); p != "" {
		return p
	}
	return defaultRouteOverridePath(a.cfg.OverridePath)
}

func normalizeRouteOverride(value string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(value, "\ufeff")))
	switch v {
	case "", "auto":
		return "auto", true
	case "direct", "proxy":
		return v, true
	default:
		return "auto", false
	}
}

func (a *ClientApp) readRouteOverride() string {
	path := a.routeOverridePath()
	st, err := os.Stat(path)
	if err != nil {
		a.routeOverrideMu.Lock()
		a.routeOverrideCache = routeOverrideCache{path: path, exists: false, value: "auto"}
		a.routeOverrideMu.Unlock()
		return "auto"
	}
	a.routeOverrideMu.Lock()
	if a.routeOverrideCache.exists &&
		a.routeOverrideCache.path == path &&
		os.SameFile(a.routeOverrideCache.info, st) &&
		a.routeOverrideCache.modTime.Equal(st.ModTime()) &&
		a.routeOverrideCache.size == st.Size() &&
		time.Since(st.ModTime()) >= statCacheSettleAge {
		val := a.routeOverrideCache.value
		a.routeOverrideMu.Unlock()
		return val
	}
	a.routeOverrideMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return "auto"
	}
	val, ok := normalizeRouteOverride(string(data))
	if !ok {
		val = "auto"
	}
	a.routeOverrideMu.Lock()
	a.routeOverrideCache = routeOverrideCache{
		path:    path,
		exists:  true,
		info:    st,
		modTime: st.ModTime(),
		size:    st.Size(),
		value:   val,
	}
	a.routeOverrideMu.Unlock()
	return val
}

func (a *ClientApp) writeRouteOverride(value string) (string, error) {
	norm, ok := normalizeRouteOverride(value)
	if !ok {
		return "", errors.New("invalid route override (allowed: auto, direct, proxy)")
	}
	path := a.routeOverridePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(norm+"\n"), 0o600); err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	a.routeOverrideMu.Lock()
	if err == nil {
		a.routeOverrideCache = routeOverrideCache{
			path:    path,
			exists:  true,
			info:    st,
			modTime: st.ModTime(),
			size:    st.Size(),
			value:   norm,
		}
	} else {
		a.routeOverrideCache = routeOverrideCache{}
	}
	a.routeOverrideMu.Unlock()
	return norm, nil
}

func parseRegionTimestamp(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts, nil
	}
	return time.Parse(time.RFC3339, s)
}

func (a *ClientApp) readRegionHint() (RegionHint, time.Time, bool) {
	path := a.regionHintPath()
	st, err := os.Stat(path)
	if err != nil {
		a.regionHintMu.Lock()
		a.regionHintCache = regionHintCache{path: path, exists: false, valid: false}
		a.regionHintMu.Unlock()
		return RegionHint{}, time.Time{}, false
	}
	a.regionHintMu.Lock()
	if a.regionHintCache.exists &&
		a.regionHintCache.path == path &&
		os.SameFile(a.regionHintCache.info, st) &&
		a.regionHintCache.modTime.Equal(st.ModTime()) &&
		a.regionHintCache.size == st.Size() &&
		time.Since(st.ModTime()) >= statCacheSettleAge {
		valid := a.regionHintCache.valid
		hint := a.regionHintCache.hint
		updated := a.regionHintCache.updated
		a.regionHintMu.Unlock()
		return hint, updated, valid
	}
	a.regionHintMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return RegionHint{}, time.Time{}, false
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	var hint RegionHint
	var updated time.Time
	valid := true
	if err := json.Unmarshal(data, &hint); err != nil {
		valid = false
	} else {
		hint.Loc = strings.ToUpper(strings.TrimSpace(hint.Loc))
		hint.SSID = strings.TrimSpace(hint.SSID)
		ts, terr := parseRegionTimestamp(hint.UpdatedAt)
		if terr != nil {
			valid = false
		} else {
			updated = ts
		}
	}
	a.regionHintMu.Lock()
	a.regionHintCache = regionHintCache{
		path:    path,
		exists:  true,
		valid:   valid,
		info:    st,
		modTime: st.ModTime(),
		size:    st.Size(),
		hint:    hint,
		updated: updated,
	}
	a.regionHintMu.Unlock()
	return hint, updated, valid
}

func (a *ClientApp) regionDirectState(st netdetect.Status, now time.Time) RouteState {
	override := a.readRouteOverride()
	curSSID := strings.TrimSpace(st.SSID)
	rs := RouteState{
		Override: override,
		SSID:     curSSID,
	}
	if isDirectUpstream(a.cfg.UpstreamSOCKS5) {
		rs.Active = true
		rs.Reason = "upstream-direct"
		return rs
	}
	if st.EffectiveMode == netdetect.ModeSatellite ||
		st.EffectiveMode == netdetect.ModeSatelliteLossless ||
		st.InitialRTO >= 1500 {
		rs.Active = false
		rs.Reason = "satellite-forced-proxy"
		return rs
	}
	if override == "proxy" {
		rs.Active = false
		rs.Reason = "manual-proxy"
		return rs
	}
	if override == "direct" {
		rs.Active = true
		rs.Reason = "manual-direct"
		return rs
	}
	if !a.cfg.RegionAutoDirect {
		rs.Active = false
		rs.Reason = "disabled"
		return rs
	}

	hint, updated, ok := a.readRegionHint()
	if !ok {
		rs.Active = false
		rs.Reason = "hint-missing-or-expired"
		return rs
	}
	rs.HintSSID = hint.SSID
	age := now.Sub(updated)
	rs.HintAgeSec = max0(int64(age.Seconds()))
	if age > regionHintTTL || age < -regionHintFutureSkew {
		rs.Active = false
		rs.Reason = "hint-missing-or-expired"
		return rs
	}
	if !hint.IsOverseas {
		rs.Active = false
		rs.Reason = "hint-not-overseas"
		return rs
	}
	if blockedDirectRegions[hint.Loc] {
		rs.Active = false
		rs.Reason = "region-blocked"
		return rs
	}
	if curSSID == "" || !strings.EqualFold(curSSID, hint.SSID) {
		rs.Active = false
		rs.Reason = "ssid-mismatch"
		return rs
	}
	rs.Active = true
	rs.Region = hint.Loc
	rs.Reason = "overseas-hint-matched"
	return rs
}

func (a *ClientApp) isRegionDirectActive() bool {
	return a.regionDirectState(a.detector.Status(), time.Now()).Active
}

func (a *ClientApp) relayShouldDialDirectFromState(prof RelayProfile, rs RouteState) bool {
	if rs.Reason == "upstream-direct" {
		return true
	}
	if rs.Reason == "manual-proxy" {
		return false
	}
	if rs.Reason == "satellite-forced-proxy" {
		return !a.cfg.RegionAutoDirect && prof.DirectRelay && rs.Override == "auto"
	}
	return prof.DirectRelay || rs.Active
}

func (a *ClientApp) relayShouldDialDirect(prof RelayProfile) bool {
	return a.relayShouldDialDirectFromState(prof, a.regionDirectState(a.detector.Status(), time.Now()))
}

func (a *ClientApp) inUpstreamDirectCooldown(now time.Time) bool {
	if a == nil {
		return false
	}
	until := a.upstreamDirectCooldownUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (a *ClientApp) clearUpstreamDirectCooldown() {
	if a == nil {
		return
	}
	a.upstreamDirectCooldownUntil.Store(0)
}

func isDirectTLSFallbackError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return !strings.Contains(msg, "relay cert sha256 mismatch") &&
		!strings.Contains(msg, "relay_cert_sha256 is empty") &&
		!strings.Contains(msg, "relay presented no certificate")
}

func (a *ClientApp) dynamicDirectTLSWithConfig(upstream string, baseTLS *tls.Config) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		makeTLSConfig := func() *tls.Config {
			if baseTLS != nil {
				cfg := baseTLS.Clone()
				cfg.ServerName = host
				return cfg
			}
			return &tls.Config{
				ServerName: host,
				MinVersion: tls.VersionTLS12,
			}
		}
		dialDirect := func(parent context.Context) (net.Conn, bool, error) {
			primary, cancel := context.WithTimeout(parent, relayDirectDialTimeout)
			defer cancel()
			rawConn, derr := (&net.Dialer{
				Timeout:   relayDirectDialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext(primary, network, address)
			if derr != nil {
				return nil, false, derr
			}
			secured := tls.Client(rawConn, makeTLSConfig())
			if herr := secured.HandshakeContext(primary); herr != nil {
				_ = rawConn.Close()
				return nil, true, herr
			}
			return secured, false, nil
		}
		dialBackup := func(parent context.Context) (net.Conn, error) {
			backup, cancel := context.WithTimeout(parent, 15*time.Second)
			defer cancel()
			tunnel, derr := socks5.Dial(backup, upstream, address)
			if derr != nil {
				return nil, derr
			}
			secured := tls.Client(tunnel, makeTLSConfig())
			if herr := secured.HandshakeContext(backup); herr != nil {
				_ = tunnel.Close()
				return nil, herr
			}
			return secured, nil
		}

		if !a.isRegionDirectActive() {
			return dialBackup(ctx)
		}
		now := time.Now()
		if a.inUpstreamDirectCooldown(now) {
			conn, berr := dialBackup(ctx)
			if berr == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, berr
			}
			a.clearUpstreamDirectCooldown()
			directConn, _, derr := dialDirect(ctx)
			if derr == nil {
				return directConn, nil
			}
			return nil, berr
		}

		conn, handshakePhase, derr := dialDirect(ctx)
		if derr == nil {
			a.clearUpstreamDirectCooldown()
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, derr
		}
		if handshakePhase {
			if !isDirectTLSFallbackError(derr) {
				return nil, derr
			}
		} else if !relayNetworkFailure(derr) {
			return nil, derr
		}
		secured, berr := dialBackup(ctx)
		if berr != nil {
			return nil, berr
		}
		wasCooldown := a.inUpstreamDirectCooldown(time.Now())
		a.upstreamDirectCooldownUntil.Store(time.Now().Add(relayDirectFallbackCooldown).UnixNano())
		if !wasCooldown {
			log.Printf("[ROUTE] direct upstream dial failed (err=%s); using SOCKS5 fallback for %s",
				sanitizeRelayErr(derr, "", ""), relayDirectFallbackCooldown)
		}
		return secured, nil
	}
}

func (a *ClientApp) dialPassthrough(ctx context.Context, target string) (net.Conn, error) {
	if isDirectUpstream(a.cfg.UpstreamSOCKS5) {
		d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		return d.DialContext(ctx, "tcp", target)
	}
	if !a.isRegionDirectActive() {
		return socks5.Dial(ctx, a.cfg.UpstreamSOCKS5, target)
	}

	dialDirect := func(parent context.Context) (net.Conn, error) {
		primary, cancel := context.WithTimeout(parent, relayDirectDialTimeout)
		defer cancel()
		d := &net.Dialer{Timeout: relayDirectDialTimeout, KeepAlive: 30 * time.Second}
		return d.DialContext(primary, "tcp", target)
	}
	dialBackup := func(parent context.Context) (net.Conn, error) {
		backup, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()
		return socks5.Dial(backup, a.cfg.UpstreamSOCKS5, target)
	}

	now := time.Now()
	if a.inUpstreamDirectCooldown(now) {
		conn, berr := dialBackup(ctx)
		if berr == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, berr
		}
		a.clearUpstreamDirectCooldown()
		directConn, derr := dialDirect(ctx)
		if derr == nil {
			return directConn, nil
		}
		return nil, berr
	}

	conn, derr := dialDirect(ctx)
	if derr == nil {
		a.clearUpstreamDirectCooldown()
		return conn, nil
	}
	if ctx.Err() != nil || !relayNetworkFailure(derr) {
		return nil, derr
	}
	bconn, berr := dialBackup(ctx)
	if berr != nil {
		return nil, berr
	}
	wasCooldown := a.inUpstreamDirectCooldown(time.Now())
	a.upstreamDirectCooldownUntil.Store(time.Now().Add(relayDirectFallbackCooldown).UnixNano())
	if !wasCooldown {
		log.Printf("[ROUTE] direct passthrough dial failed (err=%s); using SOCKS5 fallback for %s",
			sanitizeRelayErr(derr, "", ""), relayDirectFallbackCooldown)
	}
	return bconn, nil
}

func (a *ClientApp) handleRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Query().Has("set") {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed for set (use POST)", http.StatusMethodNotAllowed)
			return
		}
		setVal := strings.TrimSpace(r.URL.Query().Get("set"))
		if setVal == "" {
			http.Error(w, "invalid route (allowed: auto, direct, proxy)", http.StatusBadRequest)
			return
		}
		norm, err := a.writeRouteOverride(setVal)
		if err != nil {
			http.Error(w, "invalid route (allowed: auto, direct, proxy)", http.StatusBadRequest)
			return
		}
		a.closeIdleConnections()
		a.wakeAutoBroadbandGuard()
		rs := a.regionDirectState(a.detector.Status(), time.Now())
		log.Printf("[ROUTE] route override updated: set=%s active=%t reason=%s region=%q ssid=%q",
			norm, rs.Active, rs.Reason, rs.Region, rs.SSID)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(rs)
		return
	}
	rs := a.regionDirectState(a.detector.Status(), time.Now())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(rs)
}
