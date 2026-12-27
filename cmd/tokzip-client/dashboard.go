package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

type RelayHealthItem struct {
	Name          string `json:"name"`
	OK            bool   `json:"ok"`
	CacheBytes    int64  `json:"cache_bytes"`
	CacheChunks   int64  `json:"cache_chunks"`
	MissingReqs   int64  `json:"missing_reqs"`
	Reqs          int64  `json:"reqs"`
	RawBytes      int64  `json:"raw_bytes"`
	WireBytes     int64  `json:"wire_bytes"`
	DownRawBytes  int64  `json:"down_raw_bytes"`
	DownWireBytes int64  `json:"down_wire_bytes"`
	RecipesCached int64  `json:"recipes_cached"`
	LatencyMs     int64  `json:"latency_ms"`
	Error         string `json:"error"`

	CacheCapacityBytes int64    `json:"cache_capacity_bytes,omitempty"`
	MaxInnerBytes      int64    `json:"max_inner_bytes,omitempty"`
	DownlinkGzip       *bool    `json:"downlink_gzip,omitempty"`
	Skipped            bool     `json:"skipped,omitempty"`
	SkipReason         string   `json:"skip_reason,omitempty"`
	MatchHosts         []string `json:"match_hosts,omitempty"`
}

type RelayHealthResponse struct {
	CheckedAt   string            `json:"checked_at"`
	ActiveRelay string            `json:"active_relay"`
	Relays      []RelayHealthItem `json:"relays"`
}

type serverHealthzPayload struct {
	OK            bool  `json:"ok"`
	Reqs          int64 `json:"reqs"`
	RawBytes      int64 `json:"raw_bytes"`
	WireBytes     int64 `json:"wire_bytes"`
	DownRawBytes  int64 `json:"down_raw_bytes"`
	DownWireBytes int64 `json:"down_wire_bytes"`
	MissingReqs   int64 `json:"missing_reqs"`
	CacheChunks   int64 `json:"cache_chunks"`
	CacheBytes    int64 `json:"cache_bytes"`
	RecipesCached int64 `json:"recipes_cached"`

	CacheCapacityBytes int64 `json:"cache_capacity_bytes"`
	MaxInnerBytes      int64 `json:"max_inner_bytes"`
	DownlinkGzip       *bool `json:"downlink_gzip"`
}

func (a *ClientApp) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(dashboardHTML)
	}
}

func (a *ClientApp) handleRelayHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.relayHealth(r.Context()))
}

func (a *ClientApp) relayHealth(ctx context.Context) RelayHealthResponse {
	st := a.detector.Status()
	effMode, selRelay := a.selectRoute(st)
	opRelay, _ := a.resolveOperationalRelay(effMode, selRelay, time.Now())
	activeRelayName := ""
	if opRelay != nil {
		activeRelayName = opRelay.profile.Name
	} else if selRelay != nil {
		activeRelayName = selRelay.profile.Name
	}
	activeProxy := a.activeProxyHost()

	items := make([]RelayHealthItem, len(a.relays))
	var wg sync.WaitGroup
	for i, rel := range a.relays {
		wg.Add(1)
		go func(idx int, rt *relayRuntime) {
			defer wg.Done()
			items[idx] = a.probeOneRelayHealthWithProxy(ctx, idx, rt, activeProxy)
		}(i, rel)
	}
	wg.Wait()

	if ctx.Err() == nil && a.isAutoBroadbandCandidate(st) {
		for i, rel := range a.relays {
			if rel == a.defaultRelay {
				a.observeAutoBroadbandHealth(a.defaultRelay, items[i], time.Now())
				break
			}
		}
	}

	return RelayHealthResponse{
		CheckedAt:   time.Now().Format(time.RFC3339),
		ActiveRelay: activeRelayName,
		Relays:      items,
	}
}

func (a *ClientApp) probeOneRelayHealth(parentCtx context.Context, idx int, rt *relayRuntime) RelayHealthItem {
	return a.probeOneRelayHealthWithProxy(parentCtx, idx, rt, a.activeProxyHost())
}

func (a *ClientApp) probeOneRelayHealthWithProxy(parentCtx context.Context, idx int, rt *relayRuntime, activeProxy string) RelayHealthItem {
	name := strings.TrimSpace(rt.profile.Name)
	if name == "" {
		name = fmt.Sprintf("relay-%d", idx)
	}
	item := RelayHealthItem{Name: name}

	if rt.profile.NodeBound && len(rt.profile.MatchHosts) > 0 && activeProxy != "" && !rt.matchesHost(activeProxy) {
		item.Skipped = true
		item.SkipReason = "node-mismatch"
		item.MatchHosts = append([]string(nil), rt.profile.MatchHosts...)
		return item
	}

	hzURL, err := relayHealthURL(rt.profile.RelayURL)
	if err != nil {
		item.Error = sanitizeRelayErr(err, rt.profile.RelayPSK, rt.profile.RelayCertSHA256)
		return item
	}
	client := rt.nextFastClient()
	if client == nil {
		item.Error = "relay client not initialized"
		return item
	}

	ctx, cancel := context.WithTimeout(parentCtx, AutoBroadbandProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hzURL, nil)
	if err != nil {
		item.Error = sanitizeRelayErr(err, rt.profile.RelayPSK, rt.profile.RelayCertSHA256)
		return item
	}
	if rt.profile.RelayPSK != "" {
		req.Header.Set("X-Relay-Auth", rt.profile.RelayPSK)
	}

	probeStarted := time.Now().UnixNano()
	t0 := time.Now()
	resp, err := client.Do(req)
	item.LatencyMs = max0(time.Since(t0).Milliseconds())
	if err != nil {
		item.Error = sanitizeRelayErr(err, rt.profile.RelayPSK, rt.profile.RelayCertSHA256)
		return item
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		item.Error = "read healthz body failed"
		return item
	}
	if resp.StatusCode != http.StatusOK {
		item.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return item
	}

	var payload serverHealthzPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		item.Error = "invalid healthz json"
		return item
	}

	item.OK = payload.OK
	item.CacheBytes = payload.CacheBytes
	item.CacheCapacityBytes = payload.CacheCapacityBytes
	item.MaxInnerBytes = payload.MaxInnerBytes
	item.DownlinkGzip = payload.DownlinkGzip
	item.CacheChunks = payload.CacheChunks
	item.MissingReqs = payload.MissingReqs
	item.Reqs = payload.Reqs
	item.RawBytes = payload.RawBytes
	item.WireBytes = payload.WireBytes
	item.DownRawBytes = payload.DownRawBytes
	item.DownWireBytes = payload.DownWireBytes
	item.RecipesCached = payload.RecipesCached
	if !payload.OK {
		item.Error = "relay reported ok=false"
	} else if item.LatencyMs <= AutoBroadbandRecoverLatencyMs && rt.isCircuitOpen(time.Now()) && rt.circuitOpenedAt.Load() <= probeStarted {
		rt.clearCircuit()
		log.Printf("[CIRCUIT] relay=%s recovered early via /healthz (%dms)", name, item.LatencyMs)
	}
	return item
}

func relayHealthURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid relay url")
	}
	p := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(p, "/v1/relay") {
		p = strings.TrimSuffix(p, "/v1/relay")
	}
	u.Path = p + "/healthz"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func sanitizeRelayErr(err error, psk string, certFP string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if strings.Contains(msg, "relay cert sha256 mismatch") {
		return "relay cert sha256 mismatch"
	}
	if psk != "" {
		msg = strings.ReplaceAll(msg, psk, "[REDACTED]")
	}
	if fp := strings.TrimSpace(certFP); len(fp) >= 8 {
		msg = strings.ReplaceAll(msg, fp, "[REDACTED]")
		msg = strings.ReplaceAll(msg, strings.ToLower(fp), "[REDACTED]")
		msg = strings.ReplaceAll(msg, strings.ToUpper(fp), "[REDACTED]")
	}
	return msg
}
