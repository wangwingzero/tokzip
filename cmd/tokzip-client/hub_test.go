package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
	"github.com/wangwingzero/tokzip/internal/netdetect"
)

func TestHubPausePersistsWithoutChangingOverride(test *testing.T) {
	dir := test.TempDir()
	path := filepath.Join(dir, "hub.json")
	override := filepath.Join(dir, "mode.override")
	if err := os.WriteFile(override, []byte("metered\n"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := &ClientApp{defaultRelay: &relayRuntime{}, detector: netdetect.NewDetector(override)}
	for _, paused := range []bool{false, true, true, false} {
		if err := setHubPause(path, paused); err != nil {
			test.Fatal(err)
		}
		if hubPaused(path) != paused {
			test.Fatal("pause flag not persisted")
		}
		app.hubPaused.Store(paused)
		mode, relay := app.selectRoute(app.detector.Status())
		if paused && (mode != netdetect.ModeBypass || relay != nil) || !paused && (mode != netdetect.ModeMetered || relay == nil) {
			test.Fatalf("unexpected mode %s paused=%v", mode, paused)
		}
	}
	if data, err := os.ReadFile(override); err != nil || string(data) != "metered\n" {
		test.Fatal("pause changed the profile override")
	}
}

func TestHubDashboardIsolation(test *testing.T) {
	testCA, _, err := certs.GenerateAndSaveCA(test.TempDir(), []string{lifecycleHost}, true)
	if err != nil {
		test.Fatal(err)
	}
	config := &hubConfig{ID: "known-hub", Path: filepath.Join(test.TempDir(), "hub.json"), Profiles: []hubProfile{
		{Name: "First", Config: Config{ListenAddr: "127.0.0.1:10041", AdminAddr: "127.0.0.1:10042", RelayPSK: "private-value"}},
		{Name: "Second", Config: Config{ListenAddr: "127.0.0.1:10043", AdminAddr: "127.0.0.1:10044"}},
		{Name: "Missing", LoadError: "missing configuration"},
	}}
	hub := newClientHub(config)
	for index, channel := range hub.channels[:2] {
		settings := channel.profile.Config
		settings.OverridePath = filepath.Join(test.TempDir(), "mode.override")
		app := NewClientApp(settings, testCA)
		app.totalReqs.Add(int64(index + 3))
		channel.setApp(app, "")
	}
	server := httptest.NewServer(hub)
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	if !sameHub(address, config.ID) || sameHub(address, "different-hub") {
		test.Fatal("existing hub identity mismatch")
	}
	for _, check := range []struct {
		method, path string
		code         int
	}{{"GET", "/", 200}, {"GET", "/api/status", 200}, {"POST", "/api/status", 405}, {"GET", "/mode", 404}, {"HEAD", "/", 200}} {
		request := httptest.NewRequest(check.method, "http://127.0.0.1"+check.path, nil)
		response := httptest.NewRecorder()
		hub.ServeHTTP(response, request)
		if response.Code != check.code || strings.Contains(response.Body.String(), "private-value") || check.method == "HEAD" && response.Body.Len() != 0 {
			test.Fatalf("unexpected response to %v, status %d", check, response.Code)
		}
		if check.path == "/api/status" && check.method == "GET" {
			var status struct{ Profiles []hubStatus }
			if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil || len(status.Profiles) != 3 || status.Profiles[0].Stats["total_requests"] != float64(3) || status.Profiles[1].Stats["total_requests"] != float64(4) || status.Profiles[2].Error == "" || status.Profiles[2].Stats != nil {
				test.Fatal("profile snapshots were not isolated")
			}
		}
	}
}

func TestHubReadinessRequiresBothListeners(test *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer occupied.Close()
	testCA, _, err := certs.GenerateAndSaveCA(test.TempDir(), []string{lifecycleHost}, true)
	if err != nil {
		test.Fatal(err)
	}
	settings := Config{OverridePath: filepath.Join(test.TempDir(), "mode.override"), AdminAddr: "127.0.0.1:0", ListenAddr: occupied.Addr().String()}
	app := NewClientApp(settings, testCA)
	ctx, cancel := context.WithTimeout(test.Context(), 3*time.Second)
	defer cancel()
	if err := app.run(ctx, func() { test.Error("claimed a conflicting proxy"); cancel() }); err == nil {
		test.Fatal("expected a bind failure")
	}
	if err := occupied.Close(); err != nil {
		test.Fatal(err)
	}
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- app.run(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case <-ctx.Done():
		test.Fatal("missing ready notification")
	}
	conn, err := net.DialTimeout("tcp", settings.ListenAddr, time.Second)
	if err != nil {
		test.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		test.Fatal(err)
	}
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
		test.Fatal("listener did not accept a SOCKS request")
	}
	cancel()
	if err := <-done; err != nil {
		test.Fatal(err)
	}
}

func TestHubUntrustedProfileKeepsProxyInBypass(test *testing.T) {
	dir := test.TempDir()
	settings := Config{
		OverridePath: filepath.Join(dir, "mode.override"), CertDir: dir, UpstreamSOCKS5: "direct",
		ListenAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0", AutoBroadband: true,
		Relays: []RelayProfile{{Name: "invalid", Default: true, BroadbandDedup: true}},
	}
	if err := os.WriteFile(settings.OverridePath, []byte("metered"), 0o600); err != nil {
		test.Fatal(err)
	}
	hub := newClientHub(&hubConfig{Path: filepath.Join(dir, "hub.json"), Profiles: []hubProfile{{Name: "test", Config: settings}}})
	channel := hub.channels[0]
	ctx, cancel := context.WithTimeout(test.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { channel.run(ctx); close(done) }()
	select {
	case <-channel.wakeup:
	case <-ctx.Done():
		test.Fatal("no degraded status")
	}
	for _, paused := range []bool{false, true, false} {
		if err := setHubPause(hub.config.Path, paused); err != nil {
			test.Fatal(err)
		}
		hub.refreshPause()
		status := channel.snapshot(ctx)
		if status.Error == "" || status.Stats["effective_mode"] != netdetect.ModeBypass || status.Health != nil || channel.gatewayReady() {
			test.Fatal("missing CA should keep the local proxy in bypass without claiming Magpie")
		}
	}
	cancel()
	<-done
}

func TestHubHealthRefreshPreservesLastSample(test *testing.T) {
	settings := Config{OverridePath: filepath.Join(test.TempDir(), "mode.override"), RelayURL: "invalid"}
	if err := os.WriteFile(settings.OverridePath, []byte("bypass"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(settings, nil)
	old := &RelayHealthResponse{CheckedAt: time.Now().Add(-time.Minute).Format(time.RFC3339)}
	channel := &hubChannel{app: app, health: &hubRouteHealth{app: app, result: old}}
	if status := channel.snapshot(test.Context()); status.Health != old {
		test.Fatal("old result disappeared during refresh")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		status := channel.snapshot(test.Context())
		if status.Health != nil && status.Health != old && len(status.Health.Relays) == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	test.Fatal("health refresh was not published")
}

func hubTestRelay(test *testing.T, transport roundTripFunc) *ClientApp {
	test.Helper()
	settings := Config{OverridePath: filepath.Join(test.TempDir(), "mode.override"), RelayURL: "https://relay.test/v1/relay"}
	if err := os.WriteFile(settings.OverridePath, []byte("metered"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(settings, nil)
	app.defaultRelay.fastClients = []*http.Client{{Transport: transport}}
	return app
}

func awaitHubHealth(test *testing.T, channel *hubChannel) *RelayHealthResponse {
	test.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if result := channel.snapshot(test.Context()).Health; result != nil {
			return result
		}
		time.Sleep(time.Millisecond)
	}
	test.Fatal("no relay health result")
	return nil
}

func TestHubHealthFollowsProxyAndSelectedRelay(test *testing.T) {
	probes := make(chan string, 16)
	transport := func(request *http.Request) (*http.Response, error) {
		probes <- request.URL.Path
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	}
	app := hubTestRelay(test, transport)
	channel := &hubChannel{}
	channel.setApp(app, "")
	app.setActiveProxyHost("one.test")
	first := awaitHubHealth(test, channel)
	for range 10 {
		if channel.snapshot(test.Context()).Health != first {
			test.Fatal("unchanged route discarded a fresh sample")
		}
	}
	app.setActiveProxyHost("two.test")
	if channel.snapshot(test.Context()).Health != nil {
		test.Fatal("previous proxy sample shown after exit changed")
	}
	second := awaitHubHealth(test, channel)
	if second == first || second.ActiveRelay != "default" {
		test.Fatal("missing fresh sample for the same relay on the new proxy")
	}
	if err := app.detector.SetOverride("bypass"); err != nil {
		test.Fatal(err)
	}
	if channel.snapshot(test.Context()).Health != nil || awaitHubHealth(test, channel).ActiveRelay != "" {
		test.Fatal("selected relay changed without refreshing the sample")
	}
	replacement := hubTestRelay(test, transport)
	replacement.setActiveProxyHost("two.test")
	if err := replacement.detector.SetOverride("bypass"); err != nil {
		test.Fatal(err)
	}
	channel.setApp(replacement, "")
	if channel.snapshot(test.Context()).Health != nil || awaitHubHealth(test, channel).ActiveRelay != "" {
		test.Fatal("sample survived instance replacement")
	}
	if len(probes) != 4 {
		test.Fatalf("got %d probes for four distinct routes", len(probes))
	}
}

func TestHubHealthCancelsOldProbeOnProxyChange(test *testing.T) {
	started := make(chan context.Context, 2)
	release := make(chan struct{})
	defer close(release)
	app := hubTestRelay(test, func(request *http.Request) (*http.Response, error) {
		started <- request.Context()
		select {
		case <-request.Context().Done():
			return nil, request.Context().Err()
		case <-release:
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	channel := &hubChannel{}
	channel.setApp(app, "")
	app.setActiveProxyHost("one.test")
	channel.snapshot(test.Context())
	var previous context.Context
	select {
	case previous = <-started:
	case <-time.After(2 * time.Second):
		test.Fatal("first probe did not start")
	}
	app.setActiveProxyHost("two.test")
	channel.snapshot(test.Context())
	select {
	case <-previous.Done():
	case <-time.After(time.Second):
		test.Fatal("superseded probe left running")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		test.Fatal("new route was blocked by the old probe")
	}
	if result := channel.snapshot(test.Context()).Health; result != nil {
		test.Fatal("published the failed old probe for the new exit")
	}
}
