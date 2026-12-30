package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
)

//go:embed hub.html
var hubHTML []byte

type clientHub struct {
	config   *hubConfig
	channels []*hubChannel
	paused   atomic.Bool
	ctx      context.Context
}

type hubChannel struct {
	profile        hubProfile
	regionHintPath string
	bridge         *magpieBridge
	wakeup         chan struct{}
	mu             sync.Mutex
	app            *ClientApp
	failure        string
	gateway        string
	health         *hubRouteHealth
	paused         bool
}

type hubRouteHealth struct {
	app     *ClientApp
	relay   string
	proxy   string
	result  *RelayHealthResponse
	refresh time.Time
	cancel  context.CancelFunc
}

type hubStatus struct {
	Name                string               `json:"name"`
	Agents              []string             `json:"agents"`
	ProxyPort           int                  `json:"proxy_port"`
	AdminURL            string               `json:"admin_url,omitempty"`
	Stats               map[string]any       `json:"stats,omitempty"`
	Health              *RelayHealthResponse `json:"health,omitempty"`
	Error               string               `json:"error,omitempty"`
	Gateway             string               `json:"gateway,omitempty"`
	Connections         *int                 `json:"connections,omitempty"`
	UpstreamConnections *int                 `json:"upstream_connections,omitempty"`
}

func hubPaused(path string) bool {
	_, err := os.Stat(path + ".paused")
	return !errors.Is(err, os.ErrNotExist)
}

func setHubPause(path string, paused bool) error {
	if paused {
		return os.WriteFile(path+".paused", []byte("paused\n"), 0o600)
	}
	err := os.Remove(path + ".paused")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func newClientHub(config *hubConfig) *clientHub {
	hub := &clientHub{config: config, ctx: context.Background()}
	hub.paused.Store(hubPaused(config.Path))
	regionHintPath := filepath.Join(filepath.Dir(config.Path), "network-region.json")
	for _, profile := range config.Profiles {
		channel := &hubChannel{
			profile: profile, regionHintPath: regionHintPath, failure: profile.LoadError, paused: hub.paused.Load(),
			wakeup: make(chan struct{}, 1),
		}
		if profile.MagpieCLI != "" {
			statePath := config.Path + ".magpie"
			if profile.LoadError != "" {
				channel.bridge = recoverMagpieBridge(profile.MagpieCLI, statePath)
				channel.notifyGateway()
			} else {
				channel.bridge = newMagpieBridge(profile.MagpieCLI, statePath, "socks5://"+profile.Config.ListenAddr)
			}
		}
		hub.channels = append(hub.channels, channel)
	}
	return hub
}

func (channel *hubChannel) notifyGateway() {
	select {
	case channel.wakeup <- struct{}{}:
	default:
	}
}

func (channel *hubChannel) clearHealthLocked() {
	if channel.health != nil && channel.health.cancel != nil {
		channel.health.cancel()
	}
	channel.health = nil
}

func (channel *hubChannel) setApp(app *ClientApp, failure string) {
	channel.mu.Lock()
	if app != nil {
		app.hubPaused.Store(channel.paused || failure != "")
	}
	channel.app, channel.failure = app, failure
	channel.clearHealthLocked()
	channel.mu.Unlock()
	channel.notifyGateway()
}

func (hub *clientHub) refreshPause() {
	paused := hubPaused(hub.config.Path)
	if hub.paused.Swap(paused) == paused {
		return
	}
	for _, channel := range hub.channels {
		channel.mu.Lock()
		channel.paused = paused
		channel.clearHealthLocked()
		if channel.app != nil {
			channel.app.hubPaused.Store(paused || channel.failure != "")
		}
		channel.mu.Unlock()
		channel.notifyGateway()
	}
}

func (channel *hubChannel) run(ctx context.Context) {
	if channel.profile.LoadError != "" {
		return
	}
	for ctx.Err() == nil {
		settings := channel.profile.Config
		if strings.TrimSpace(settings.RegionHintPath) == "" && channel.regionHintPath != "" {
			settings.RegionHintPath = channel.regionHintPath
		}
		ca, err := certs.LoadCA(settings.CertDir)
		var warning string
		switch {
		case err != nil:
			warning = "无法读取通道证书，当前仅透传。"
		case len(buildAllowedDomains(settings.TargetDomains, ca).List()) == 0:
			warning = "通道域名与证书范围不匹配，当前仅透传。"
		case certs.VerifySystemTrust(ca, "") != nil:
			warning = "系统未信任此通道证书，当前仅透传。"
		}
		if warning != "" {
			ca = nil
			settings.Relays, settings.RelayURL, settings.TargetDomains = nil, "", nil
		}
		app := NewClientApp(settings, ca)
		if warning != "" {
			app.allowedDomains = certs.NewExactDomainAllowlist(nil)
			app.hubPaused.Store(true)
		}
		err = app.run(ctx, func() { channel.setApp(app, warning) })
		if ctx.Err() != nil {
			return
		}
		log.Printf("hub channel %s stopped: %v", channel.profile.Name, err)
		channel.setApp(nil, "本机通道未启动，请检查代理或管理端口是否被占用。稍后自动重试。")
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

func (channel *hubChannel) gatewayReady() bool {
	channel.mu.Lock()
	defer channel.mu.Unlock()
	return channel.app != nil && channel.failure == "" && !channel.paused
}

func (channel *hubChannel) syncGateway(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	defer func() {
		if _, err := channel.bridge.restoreOnExit(); err != nil {
			if errors.Is(err, errMagpieOffline) {
				log.Printf("hub: Magpie offline on exit; proxy restore deferred: %v", err)
			} else {
				log.Printf("hub: could not restore Magpie proxy on exit: %v", err)
			}
		}
	}()
	startTray := channel.profile.StartTray
	for {
		select {
		case <-ctx.Done():
			return
		case <-channel.wakeup:
		case <-ticker.C:
		}
		ready := channel.gatewayReady()
		status, err := channel.bridge.syncContext(ctx, ready && ctx.Err() == nil)
		if err != nil {
			status = "Magpie 代理设置未确认，将自动重试。"
		} else if startTray && ready && status == magpieProxyReady && ctx.Err() == nil {
			if err := channel.bridge.startTrayIfNeeded(); err != nil {
				status = "Magpie 代理已设置，托盘运行状态未确认。"
			} else {
				startTray = false
			}
		}
		channel.mu.Lock()
		channel.gateway = status
		channel.mu.Unlock()
	}
}

func (channel *hubChannel) snapshot(ctx context.Context) hubStatus {
	profile := channel.profile
	status := hubStatus{Name: profile.Name, Agents: profile.Agents, ProxyPort: hubPort(profile.Config.ListenAddr)}
	channel.mu.Lock()
	app := channel.app
	status.Error, status.Gateway = channel.failure, channel.gateway
	if app != nil {
		status.Stats = app.statsSnapshot(12)
		if !channel.paused && len(app.relays) != 0 {
			status.Health = channel.routeHealthLocked(ctx, app, status.Stats["active_relay"].(string), status.Stats["active_proxy_host"].(string))
		}
	}
	channel.mu.Unlock()
	if app != nil {
		status.AdminURL = "http://" + profile.Config.AdminAddr + "/"
		status.Connections, status.UpstreamConnections = hubConnectionCounts(profile.ProcessNames, status.ProxyPort, hubPort(profile.Config.UpstreamSOCKS5))
	}
	return status
}

func (channel *hubChannel) routeHealthLocked(ctx context.Context, app *ClientApp, relay, proxy string) *RelayHealthResponse {
	state := channel.health
	if state == nil || state.app != app || state.relay != relay || state.proxy != proxy {
		channel.clearHealthLocked()
		state = &hubRouteHealth{app: app, relay: relay, proxy: proxy}
		channel.health = state
	}
	if state.cancel == nil && time.Now().After(state.refresh) && ctx.Err() == nil {
		probe, cancel := context.WithCancel(ctx)
		state.cancel = cancel
		go channel.checkHealth(probe, state)
	}
	return state.result
}

func (channel *hubChannel) checkHealth(ctx context.Context, state *hubRouteHealth) {
	result := state.app.relayHealth(ctx)
	channel.mu.Lock()
	defer channel.mu.Unlock()
	if channel.health != state {
		return
	}
	defer state.cancel()
	state.cancel = nil
	if ctx.Err() == nil && result.ActiveRelay == state.relay && state.app.activeProxyHost() == state.proxy {
		state.result = &result
		state.refresh = time.Now().Add(30 * time.Second)
	}
}

func (hub *clientHub) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("X-Frame-Options", "DENY")
	switch request.URL.Path {
	case "/":
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		if request.Method != http.MethodHead {
			_, _ = writer.Write(hubHTML)
		}
	case "/api/status":
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("X-TokZip-Hub", hub.config.ID)
		if request.Method == http.MethodHead {
			return
		}
		profiles := make([]hubStatus, 0, len(hub.channels))
		for _, channel := range hub.channels {
			profiles = append(profiles, channel.snapshot(hub.ctx))
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"profiles": profiles, "paused": hub.paused.Load()})
	default:
		http.NotFound(writer, request)
	}
}

func sameHub(address, id string) bool {
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second, CheckRedirect: preserveRedirect}
	response, err := client.Head("http://" + address + "/api/status")
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode == http.StatusOK && id != "" && response.Header.Get("X-TokZip-Hub") == id
}

func openHubPage(address string) error {
	url := "http://" + address + "/"
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		command = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url)
	case "darwin":
		command = exec.Command("open", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

func runHub(ctx context.Context, path string, open, pause bool) error {
	config, err := loadHubConfig(path)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", config.AdminAddr)
	if err != nil {
		if !sameHub(config.AdminAddr, config.ID) {
			return fmt.Errorf("hub address unavailable: %w", err)
		}
	} else {
		defer listener.Close()
		lock, lockErr := lockHub(config.Path)
		if lockErr != nil {
			return fmt.Errorf("could not lock hub manifest: %w", lockErr)
		}
		defer lock.Close()
	}
	if open || pause {
		if err := setHubPause(config.Path, pause); err != nil {
			return err
		}
	}
	if listener == nil {
		if open {
			return openHubPage(config.AdminAddr)
		}
		return nil
	}
	if file := setupLogFile(filepath.Join(filepath.Dir(config.Path), "hub.log")); file != nil {
		defer file.Close()
	}
	hub := newClientHub(config)
	return hub.serve(ctx, listener, open)
}

func (hub *clientHub) serve(parent context.Context, listener net.Listener, open bool) error {
	ctx, cancel := context.WithCancel(parent)
	hub.ctx = ctx
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	for _, channel := range hub.channels {
		workers.Add(1)
		go func() {
			defer workers.Done()
			channel.run(ctx)
		}()
		if channel.bridge != nil {
			workers.Add(1)
			go func() {
				defer workers.Done()
				channel.syncGateway(ctx)
			}()
		}
	}
	server := &http.Server{Handler: hub, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	defer server.Close()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	if open {
		if err := openHubPage(hub.config.AdminAddr); err != nil {
			log.Print("hub: could not open the default browser")
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-done:
			return err
		case <-ticker.C:
			hub.refreshPause()
		}
	}
}
