package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
	"github.com/wangwingzero/tokzip/internal/netdetect"
	"github.com/wangwingzero/tokzip/internal/protocol"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

var Version = "dev"

const (
	FastLaneMaxFrameBytes           = 32 * 1024
	DefaultBroadbandMinBytes        = 65536
	MaxHistoryEntries               = 200
	DefaultStatsRecentLimit         = 10
	DefaultRelayFastConns           = 4
	DefaultRelayBulkConns           = 2
	MaxRelayPoolConns               = 64
	RelayCircuitFailureThreshold    = 3
	RelayCircuitOpenDuration        = 15 * time.Second
	RelayRuntimeFailureThreshold    = 5
	RelayRuntimeCircuitOpenDuration = 30 * time.Second
	ClientKnownSetMax               = 524288
	ClientKnownSetTTL               = 24 * time.Hour
	ClientRecipeCacheMax            = 2048
	ClientRecipeCacheTTL            = 24 * time.Hour
	LocalMITMMaxConcurrentStreams   = 1024
	RelayResponseHeaderTimeout      = 330 * time.Second
	DirectResponseHeaderTimeout     = 300 * time.Second
	AutoBroadbandDegradeLatencyMs   = 5000
	AutoBroadbandRecoverLatencyMs   = 3000
	AutoBroadbandDegradeStreak      = 2
	AutoBroadbandRecoverStreak      = 2
	AutoBroadbandProbeInterval      = 30 * time.Second
	AutoBroadbandProbeTimeout       = 8 * time.Second
	AutoBroadbandDegradeTTL         = 3 * time.Minute
	AutoBroadbandMinProbeGap        = 10 * time.Second
	DirectIdleConnTimeout           = 120 * time.Second
	DirectHTTP2SendPingTimeout      = 15 * time.Second
	DirectHTTP2PingTimeout          = 8 * time.Second
	RelayIdleConnTimeout            = 180 * time.Second
	RelayHTTP2SendPingTimeout       = 20 * time.Second
	RelayHTTP2PingTimeout           = 10 * time.Second
)

type RelayProfile struct {
	Name            string   `json:"name"`
	MatchHosts      []string `json:"match_hosts"`
	RelayURL        string   `json:"relay_url"`
	RelayPSK        string   `json:"relay_psk"`
	RelayCertSHA256 string   `json:"relay_cert_sha256"`
	BroadbandDedup  bool     `json:"broadband_dedup"`
	DirectRelay     bool     `json:"direct_relay,omitempty"`
	SOCKS5Fallback  bool     `json:"socks5_fallback,omitempty"`
	NodeBound       bool     `json:"node_bound,omitempty"`
	Default         bool     `json:"default,omitempty"`
}

type Config struct {
	ListenAddr         string         `json:"listen_addr"`
	AdminAddr          string         `json:"admin_addr"`
	UpstreamSOCKS5     string         `json:"upstream_socks5"`
	RelayURL           string         `json:"relay_url"`
	RelayPSK           string         `json:"relay_psk"`
	RelayCertSHA256    string         `json:"relay_cert_sha256"`
	TargetDomains      []string       `json:"target_domains,omitempty"`
	CertDir            string         `json:"cert_dir,omitempty"`
	ImageSlimEnabled   bool           `json:"image_slim_enabled"`
	ImageSlimBroadband bool           `json:"image_slim_broadband,omitempty"`
	DirectRelay        bool           `json:"direct_relay"`
	RegionAutoDirect   bool           `json:"region_auto_direct,omitempty"`
	RegionHintPath     string         `json:"region_hint_path,omitempty"`
	RouteOverridePath  string         `json:"route_override_path,omitempty"`
	OverridePath       string         `json:"override_path"`
	V2RayConfigPath    string         `json:"v2ray_config_path,omitempty"`
	BroadbandMinBytes  int            `json:"broadband_min_bytes,omitempty"`
	RelayFastConns     int            `json:"relay_fast_conns,omitempty"`
	RelayBulkConns     int            `json:"relay_bulk_conns,omitempty"`
	AutoBroadband      bool           `json:"-"`
	Relays             []RelayProfile `json:"relays,omitempty"`
}

type relayRuntime struct {
	profile         RelayProfile
	known           *protocol.KnownSet
	knownRecipes    *protocol.RecipeCache
	fastClients     []*http.Client
	bulkClients     []*http.Client
	fastNext        atomic.Uint64
	bulkNext        atomic.Uint64
	consecFailures  atomic.Int32
	runtimeFailures atomic.Int32
	circuitUntil        atomic.Int64
	circuitOpenedAt     atomic.Int64
	viaFallback         atomic.Bool
	directCooldownUntil atomic.Int64
}

func (relay *relayRuntime) inDirectCooldown(now time.Time) bool {
	if relay == nil {
		return false
	}
	until := relay.directCooldownUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (relay *relayRuntime) clearDirectCooldown() {
	if relay == nil {
		return
	}
	relay.directCooldownUntil.Store(0)
}

func (relay *relayRuntime) isCircuitOpen(now time.Time) bool {
	if relay == nil {
		return true
	}
	until := relay.circuitUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (relay *relayRuntime) recordSuccess() {
	if relay == nil {
		return
	}
	relay.consecFailures.Store(0)
	relay.runtimeFailures.Store(0)
}

func (relay *relayRuntime) clearCircuit() {
	if relay == nil {
		return
	}
	relay.consecFailures.Store(0)
	relay.runtimeFailures.Store(0)
	relay.circuitUntil.Store(0)
}

func (relay *relayRuntime) recordConnectFailure(now time.Time) bool {
	if relay == nil {
		return false
	}
	for {
		cur := relay.consecFailures.Load()
		next := cur + 1
		if next >= RelayCircuitFailureThreshold {
			if relay.consecFailures.CompareAndSwap(cur, 0) {
				openedAt := now.UnixNano()
				until := now.Add(RelayCircuitOpenDuration).UnixNano()
				relay.circuitOpenedAt.Store(openedAt)
				for {
					old := relay.circuitUntil.Load()
					if until <= old || relay.circuitUntil.CompareAndSwap(old, until) {
						break
					}
				}
				return true
			}
			continue
		}
		if relay.consecFailures.CompareAndSwap(cur, next) {
			return false
		}
	}
}

func (relay *relayRuntime) recordRuntimeFailure(now time.Time) bool {
	if relay == nil {
		return false
	}
	for {
		cur := relay.runtimeFailures.Load()
		next := cur + 1
		if next >= RelayRuntimeFailureThreshold {
			if relay.runtimeFailures.CompareAndSwap(cur, 0) {
				openedAt := now.UnixNano()
				until := now.Add(RelayRuntimeCircuitOpenDuration).UnixNano()
				relay.circuitOpenedAt.Store(openedAt)
				for {
					old := relay.circuitUntil.Load()
					if until <= old || relay.circuitUntil.CompareAndSwap(old, until) {
						break
					}
				}
				return true
			}
			continue
		}
		if relay.runtimeFailures.CompareAndSwap(cur, next) {
			return false
		}
	}
}

func isRelayRuntimeErrorStatus(resp *http.Response) bool {
	return resp != nil && resp.Header.Get("X-TokZip-Relay-Error") != ""
}

type ReqSummary struct {
	Time           string  `json:"time"`
	Path           string  `json:"path"`
	Mode           string  `json:"mode"`
	RawBytes       int     `json:"raw_bytes"`
	WireBytes      int     `json:"wire_bytes"`
	SavedBytes     int     `json:"saved_bytes"`
	SavedRatio     float64 `json:"saved_ratio"`
	ReusedChunks   int     `json:"reused_chunks"`
	NewChunks      int     `json:"new_chunks"`
	SlimmedImgs    int     `json:"slimmed_imgs"`
	RecipeDeltaHit bool    `json:"recipe_delta_hit"`
	HeaderDedupHit bool    `json:"header_dedup_hit"`
	Lane           string  `json:"lane"`
	Status         int     `json:"status"`
	TtfbMs         int64   `json:"ttfb_ms"`
	ElapsedMs      int64   `json:"elapsed_ms"`
	DownRawBytes   int64   `json:"down_raw_bytes"`
	DownWireBytes  int64   `json:"down_wire_bytes"`
	DownSavedRatio float64 `json:"down_saved_ratio"`
	Via            string  `json:"via"`
	Error          string  `json:"error,omitempty"`
}

type autoBroadbandGuardState struct {
	degraded         bool
	badStreak        int
	goodStreak       int
	lastChecked      time.Time
	lastCircuitProbe time.Time
	lastLatencyMs    int64
	reason           string
}

type ClientApp struct {
	cfg             Config
	hubPaused       atomic.Bool
	ca              *certs.CA
	allowedDomains  *certs.DomainAllowlist
	detector        *netdetect.Detector
	relays          []*relayRuntime
	defaultRelay    *relayRuntime
	slimCache       *protocol.SlimCache
	directClients   []*http.Client
	directNext      atomic.Uint64
	v2rayHostMu     sync.RWMutex
	activeProxy     string
	v2rayLastMod                time.Time
	v2rayLastSize               int64
	routeSigMu                  sync.Mutex
	lastCostBucket              string
	lastSSIDNorm                string
	lastSig                     string
	lastRouteDirectInit         bool
	lastRouteDirect             bool
	upstreamDirectCooldownUntil atomic.Int64
	regionHintMu                sync.Mutex
	regionHintCache             regionHintCache
	routeOverrideMu             sync.Mutex
	routeOverrideCache          routeOverrideCache
	autoGuardMu                 sync.Mutex
	autoGuard       autoBroadbandGuardState
	guardWakeup     chan struct{}
	startedAt       time.Time
	totalReqs       atomic.Int64
	accelReqs       atomic.Int64
	infReqs         atomic.Int64
	infRawBytes     atomic.Int64
	infWireBytes    atomic.Int64
	directSmallReqs atomic.Int64
	warmReqs        atomic.Int64
	warmRawBytes    atomic.Int64
	warmWireBytes   atomic.Int64
	totalTtfbMs     atomic.Int64
	ttfbReqs        atomic.Int64
	failOpenReqs    atomic.Int64
	streamErrors    atomic.Int64
	uncertainReqs   atomic.Int64
	passthroughCnt  atomic.Int64
	passthroughUp   atomic.Int64
	passthroughDown atomic.Int64
	totalRawBytes   atomic.Int64
	totalWireBytes  atomic.Int64
	downRawBytes    atomic.Int64
	downWireBytes   atomic.Int64
	totalSlimImgs   atomic.Int64
	totalChunksHit  atomic.Int64
	totalChunksNew  atomic.Int64
	recipeDeltaHit  atomic.Int64
	headerDedupHit  atomic.Int64
	statsEpoch      atomic.Int64
	statsResetAt    atomic.Int64
	histMu          sync.Mutex
	history         []ReqSummary
}

func defaultDataDir() string {
	la := os.Getenv("LOCALAPPDATA")
	if la == "" {
		home, _ := os.UserHomeDir()
		la = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(la, "tokzip")
}

func defaultConfigPath() string {
	return filepath.Join(defaultDataDir(), "config.json")
}

func defaultLogPath() string {
	return filepath.Join(defaultDataDir(), "client.log")
}

type instancePaths struct {
	dataDir       string
	configPath    string
	logPath       string
	certDir       string
	overridePath  string
	autoBroadband bool
}

func bindInstancePaths(flags *flag.FlagSet) *instancePaths {
	paths := &instancePaths{}
	flags.StringVar(&paths.dataDir, "data-dir", "", "Instance directory for config.json, certs, mode.override and tokzip-client.log")
	flags.StringVar(&paths.configPath, "config", defaultConfigPath(), "Path to config.json")
	flags.StringVar(&paths.logPath, "log", defaultLogPath(), "Log file path (- for stderr)")
	flags.StringVar(&paths.certDir, "cert-dir", "", "CA certificate directory")
	flags.StringVar(&paths.overridePath, "override-path", "", "Path to the mode override file")
	flags.BoolVar(&paths.autoBroadband, "auto-broadband", false, "In auto mode, allow broadband dedup through an eligible default relay when no proxy host matches")
	return paths
}

func (paths *instancePaths) loadConfig(flags *flag.FlagSet, caCommand bool) (Config, error) {
	var explicitConfig, explicitLog, explicitDataDir bool
	flags.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "config":
			explicitConfig = true
		case "log":
			explicitLog = true
		case "data-dir":
			explicitDataDir = true
		}
	})
	if explicitDataDir {
		if strings.TrimSpace(paths.dataDir) == "" {
			return Config{}, errors.New("-data-dir must not be empty")
		}
		if !explicitConfig {
			paths.configPath = filepath.Join(paths.dataDir, "config.json")
		}
		if !explicitLog {
			paths.logPath = filepath.Join(paths.dataDir, "tokzip-client.log")
		}
	}
	cfg, err := readConfig(paths.configPath, caCommand && !explicitConfig)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", paths.configPath, err)
	}
	if explicitDataDir {
		if strings.TrimSpace(cfg.CertDir) == "" {
			cfg.CertDir = filepath.Join(paths.dataDir, "certs")
		}
		if cfg.OverridePath == "" {
			cfg.OverridePath = filepath.Join(paths.dataDir, "mode.override")
		}
	}
	if paths.overridePath != "" {
		cfg.OverridePath = paths.overridePath
	}
	cfg.AutoBroadband = paths.autoBroadband
	cfg.CertDir, err = resolveCertDir(paths.certDir, cfg.CertDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve cert dir: %w", err)
	}
	return cfg, nil
}

func setupLogFile(path string) *os.File {
	if path == "" || path == "-" {
		return nil
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if info, err := os.Stat(path); err == nil && info.Size() > 2*1024*1024 {
		_ = os.WriteFile(path, nil, 0o644)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	log.SetOutput(f)
	return f
}

func readConfig(path string, optional bool) (Config, error) {
	data, err := os.ReadFile(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	var cfg *Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	if cfg == nil {
		return Config{}, errors.New("config must be a JSON object")
	}
	if err := validateRelayURLs(*cfg); err != nil {
		return Config{}, err
	}
	return *cfg, nil
}

func validateRelayURLs(cfg Config) error {
	check := func(raw, label string) error {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Scheme, "https") {
			return fmt.Errorf("%s must use an https URL", label)
		}
		return nil
	}
	if err := check(cfg.RelayURL, "relay_url"); err != nil {
		return err
	}
	for index, relay := range cfg.Relays {
		if err := check(relay.RelayURL, fmt.Sprintf("relays[%d].relay_url", index)); err != nil {
			return err
		}
	}
	return nil
}

func resolveCertDir(flagDir, cfgDir string) (string, error) {
	if d := strings.TrimSpace(flagDir); d != "" {
		return d, nil
	}
	if d := strings.TrimSpace(cfgDir); d != "" {
		return d, nil
	}
	return certs.CertDir()
}

func isDirectUpstream(upstream string) bool {
	return strings.EqualFold(strings.TrimSpace(upstream), "direct")
}

func allRelaysDirect(relays []RelayProfile) bool {
	if len(relays) == 0 {
		return false
	}
	for _, r := range relays {
		if !r.DirectRelay {
			return false
		}
	}
	return true
}

func resolveUpstreamSOCKS5(cfg Config) string {
	up := strings.TrimSpace(cfg.UpstreamSOCKS5)
	if up != "" {
		if isDirectUpstream(up) {
			return "direct"
		}
		return up
	}
	if cfg.DirectRelay || allRelaysDirect(cfg.Relays) {
		return "direct"
	}
	return "127.0.0.1:10808"
}

func buildAllowedDomains(targetDomains []string, ca *certs.CA) *certs.DomainAllowlist {
	if len(targetDomains) == 0 {
		return certs.NewDomainAllowlist(ca.PermittedDomains())
	}
	req := certs.NewExactDomainAllowlist(targetDomains).List()
	permitted := make([]string, 0, len(req))
	for _, d := range req {
		if ca.AllowsDomain(d) {
			permitted = append(permitted, d)
		} else {
			log.Printf("[WARN] tokzip-client: target_domain %q is not permitted by ca.cer (permitted=%v); skipping interception (regenerate CA with -gen-ca)", d, ca.PermittedDomains())
		}
	}
	return certs.NewExactDomainAllowlist(permitted)
}

func isInferenceRequest(path string, rawBodyLen int) bool {
	if rawBodyLen >= 4096 {
		return true
	}
	lp := strings.ToLower(path)
	return strings.Contains(lp, "generatecontent") ||
		strings.Contains(lp, "/chat/completions") ||
		strings.Contains(lp, "/responses") ||
		strings.Contains(lp, "/messages")
}

func main() {
	showVersion := flag.Bool("version", false, "Print version and exit")
	hubPath := flag.String("hub", "", "Run the profiles in a local hub manifest")
	openHub := flag.Bool("open", false, "Resume the hub and open its dashboard")
	pauseHub := flag.Bool("pause", false, "Keep hub listeners online in passthrough mode")
	paths := bindInstancePaths(flag.CommandLine)
	genCA := flag.Bool("gen-ca", false, "Generate local Name-Constrained CA (ca.cer, ca.key) and exit")
	domainsFlag := flag.String("domains", "", "Comma-separated domains for -gen-ca (default: config target_domains or built-in defaults)")
	nonCritical := flag.Bool("non-critical", false, "Mark X.509 Name Constraints non-critical when generating CA")
	verifyCA := flag.Bool("verify-ca", false, "Verify OS trust store trusts local CA and exit")
	flag.Parse()
	if *hubPath != "" || *openHub || *pauseHub {
		invalid := *hubPath == "" || *openHub && *pauseHub || flag.NArg() != 0
		flag.Visit(func(option *flag.Flag) {
			if option.Name != "hub" && option.Name != "open" && option.Name != "pause" {
				invalid = true
			}
		})
		if invalid {
			log.Fatal("usage: tokzip-client -hub <manifest.json> [-open | -pause]")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := runHub(ctx, *hubPath, *openHub, *pauseHub); err != nil {
			log.Fatalf("tokzip hub: %v", err)
		}
		return
	}

	if *showVersion {
		fmt.Printf("tokzip-client %s\n", Version)
		return
	}

	cfg, err := paths.loadConfig(flag.CommandLine, *genCA || *verifyCA)
	if err != nil {
		log.Fatalf("tokzip-client: %v", err)
	}
	certDir := cfg.CertDir
	if *genCA {
		var domains []string
		if raw := strings.TrimSpace(*domainsFlag); raw != "" {
			domains = strings.Split(raw, ",")
		} else if len(cfg.TargetDomains) > 0 {
			domains = cfg.TargetDomains
		} else {
			domains = certs.DefaultAllowedDomains
		}
		ca, cerPath, err := certs.GenerateAndSaveCA(certDir, domains, !*nonCritical)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tokzip-client: generate CA failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("CA generated: %s\n", cerPath)
		fmt.Printf("SHA256      : %s\n", ca.FingerprintSHA256())
		fmt.Printf("Critical NC : %v\n", !*nonCritical)
		fmt.Printf("Domains     : %s\n", strings.Join(ca.PermittedDomains(), ","))
		return
	}

	if *verifyCA {
		ca, err := certs.LoadCA(certDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tokzip-client: load local CA from %s failed: %v\n", certDir, err)
			os.Exit(1)
		}
		testDomain := ""
		if raw := strings.TrimSpace(*domainsFlag); raw != "" {
			if list := certs.NewExactDomainAllowlist(strings.Split(raw, ",")).List(); len(list) > 0 {
				testDomain = list[0]
			}
		}
		if err := certs.VerifySystemTrust(ca, testDomain); err != nil {
			fmt.Fprintf(os.Stderr, "tokzip-client: verify CA trust failed: %v\n", err)
			os.Exit(1)
		}
		tested := testDomain
		if tested == "" {
			if doms := ca.PermittedDomains(); len(doms) > 0 {
				tested = doms[0]
			}
		}
		fmt.Printf("CA trust verified OK: dir=%s domain=%s sha256=%s\n", certDir, tested, ca.FingerprintSHA256())
		return
	}

	if lf := setupLogFile(paths.logPath); lf != nil {
		defer lf.Close()
	}

	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:10828"
	}
	if cfg.AdminAddr == "" {
		cfg.AdminAddr = "127.0.0.1:10829"
	}
	cfg.UpstreamSOCKS5 = resolveUpstreamSOCKS5(cfg)

	ca, err := certs.LoadCA(certDir)
	if err != nil {
		log.Fatalf("tokzip-client: load local CA from %s failed: %v", certDir, err)
	}

	app := NewClientApp(cfg, ca)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := app.Run(ctx); err != nil {
		log.Fatalf("tokzip-client exited: %v", err)
	}
}

func preserveRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (profile RelayProfile) dialsDirect(upstream string) bool {
	return profile.DirectRelay || isDirectUpstream(upstream)
}

func (profile RelayProfile) allowsFallback(upstream string) bool {
	return profile.DirectRelay && profile.SOCKS5Fallback && upstream != "" && !isDirectUpstream(upstream)
}

func (relay *relayRuntime) buildClient(upstreamSOCKS5 string, dynamicDirect func() bool, allowFallback bool) *http.Client {
	prof := relay.profile
	expectedFP := strings.ToLower(strings.TrimSpace(prof.RelayCertSHA256))
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:            tls.VersionTLS13,
			InsecureSkipVerify:    true, // Verified explicitly via pinned SHA-256 leaf fingerprint
			VerifyPeerCertificate: verifyPinnedCert(expectedFP),
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       RelayIdleConnTimeout,
		ResponseHeaderTimeout: RelayResponseHeaderTimeout,
		DisableCompression:    true,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: RelayHTTP2SendPingTimeout,
			PingTimeout:     RelayHTTP2PingTimeout,
		},
	}
	if dynamicDirect != nil && upstreamSOCKS5 != "" && !isDirectUpstream(upstreamSOCKS5) {
		tr.DialTLSContext = relay.directThenSOCKS5Dynamic(tr, upstreamSOCKS5, dynamicDirect, allowFallback)
	} else if prof.allowsFallback(upstreamSOCKS5) {
		tr.DialTLSContext = relay.directThenSOCKS5(tr, upstreamSOCKS5)
	} else if prof.dialsDirect(upstreamSOCKS5) {
		tr.DialContext = (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	} else {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5.Dial(ctx, upstreamSOCKS5, addr)
		}
	}
	return &http.Client{Transport: tr, CheckRedirect: preserveRedirect}
}

func resolveRelayPoolSize(configured, fallback int) int {
	if configured <= 0 {
		return fallback
	}
	if configured > MaxRelayPoolConns {
		return MaxRelayPoolConns
	}
	return configured
}

func pickPooledClient(clients []*http.Client, counter *atomic.Uint64) *http.Client {
	n := len(clients)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return clients[0]
	}
	return clients[(counter.Add(1)-1)%uint64(n)]
}

func (relay *relayRuntime) nextFastClient() *http.Client {
	if relay == nil {
		return nil
	}
	return pickPooledClient(relay.fastClients, &relay.fastNext)
}

func (relay *relayRuntime) nextBulkClient() *http.Client {
	if relay == nil {
		return nil
	}
	return pickPooledClient(relay.bulkClients, &relay.bulkNext)
}

func (relay *relayRuntime) closeIdleConnections() {
	if relay == nil {
		return
	}
	for _, client := range relay.fastClients {
		if client != nil {
			client.CloseIdleConnections()
		}
	}
	for _, client := range relay.bulkClients {
		if client != nil {
			client.CloseIdleConnections()
		}
	}
}

func (relay *relayRuntime) buildClients(upstreamSOCKS5 string, count int, dynamicDirect func() bool, allowFallback bool) []*http.Client {
	clients := make([]*http.Client, count)
	for i := range count {
		clients[i] = relay.buildClient(upstreamSOCKS5, dynamicDirect, allowFallback)
	}
	return clients
}

func (a *ClientApp) nextDirectClient() *http.Client {
	if a == nil {
		return nil
	}
	return pickPooledClient(a.directClients, &a.directNext)
}

func (a *ClientApp) closeIdleConnections() {
	if a == nil {
		return
	}
	a.clearUpstreamDirectCooldown()
	for _, client := range a.directClients {
		if client != nil {
			client.CloseIdleConnections()
		}
	}
	for _, relay := range a.relays {
		relay.clearDirectCooldown()
		relay.viaFallback.Store(false)
		relay.closeIdleConnections()
	}
}

func buildDirectClient(app *ClientApp, upstreamSOCKS5 string) *http.Client {
	directTr := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       DirectIdleConnTimeout,
		ResponseHeaderTimeout: DirectResponseHeaderTimeout,
		DisableCompression:    true,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: DirectHTTP2SendPingTimeout,
			PingTimeout:     DirectHTTP2PingTimeout,
		},
	}
	if isDirectUpstream(upstreamSOCKS5) {
		directTr.DialContext = (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	} else if app != nil && upstreamSOCKS5 != "" {
		directTr.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		directTr.DialTLSContext = app.dynamicDirectTLSWithConfig(upstreamSOCKS5, directTr.TLSClientConfig)
		directTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5.Dial(ctx, upstreamSOCKS5, addr)
		}
	} else {
		directTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5.Dial(ctx, upstreamSOCKS5, addr)
		}
	}
	return &http.Client{Transport: directTr, CheckRedirect: preserveRedirect}
}

func NewClientApp(cfg Config, ca *certs.CA) *ClientApp {
	cfg.UpstreamSOCKS5 = resolveUpstreamSOCKS5(cfg)
	if cfg.BroadbandMinBytes <= 0 {
		cfg.BroadbandMinBytes = DefaultBroadbandMinBytes
	}
	if strings.TrimSpace(cfg.RegionHintPath) == "" {
		cfg.RegionHintPath = defaultRegionHintPath()
	}
	if strings.TrimSpace(cfg.RouteOverridePath) == "" {
		cfg.RouteOverridePath = defaultRouteOverridePath(cfg.OverridePath)
	}
	cfg.RelayFastConns = resolveRelayPoolSize(cfg.RelayFastConns, DefaultRelayFastConns)
	cfg.RelayBulkConns = resolveRelayPoolSize(cfg.RelayBulkConns, DefaultRelayBulkConns)

	profiles := make([]RelayProfile, 0, len(cfg.Relays)+1)
	if len(cfg.Relays) > 0 {
		profiles = append(profiles, cfg.Relays...)
	} else if cfg.RelayURL != "" {
		profiles = append(profiles, RelayProfile{
			Name:            "default",
			RelayURL:        cfg.RelayURL,
			RelayPSK:        cfg.RelayPSK,
			RelayCertSHA256: cfg.RelayCertSHA256,
			DirectRelay:     cfg.DirectRelay,
			Default:         true,
		})
	}

	app := &ClientApp{
		cfg:            cfg,
		ca:             ca,
		allowedDomains: buildAllowedDomains(cfg.TargetDomains, ca),
		detector:       netdetect.NewDetector(cfg.OverridePath),
		slimCache:      protocol.NewSlimCache(128 * 1024 * 1024),
		guardWakeup:    make(chan struct{}, 1),
		startedAt:      time.Now(),
	}

	for _, prof := range profiles {
		rt := &relayRuntime{
			profile:      prof,
			known:        protocol.NewKnownSetWithTTL(ClientKnownSetMax, ClientKnownSetTTL),
			knownRecipes: protocol.NewRecipeCache(ClientRecipeCacheMax, ClientRecipeCacheTTL),
		}
		var dynDirect func() bool
		allowFallback := cfg.RegionAutoDirect || prof.SOCKS5Fallback
		if cfg.UpstreamSOCKS5 != "" && !isDirectUpstream(cfg.UpstreamSOCKS5) {
			p := prof
			dynDirect = func() bool {
				return app.relayShouldDialDirect(p)
			}
		}
		rt.fastClients = rt.buildClients(cfg.UpstreamSOCKS5, cfg.RelayFastConns, dynDirect, allowFallback)
		rt.bulkClients = rt.buildClients(cfg.UpstreamSOCKS5, cfg.RelayBulkConns, dynDirect, allowFallback)
		app.relays = append(app.relays, rt)
		if prof.Default && !prof.NodeBound && app.defaultRelay == nil {
			app.defaultRelay = rt
		}
	}
	if app.defaultRelay == nil && len(app.relays) > 0 {
		app.defaultRelay = app.relays[0]
	}

	app.directClients = make([]*http.Client, cfg.RelayFastConns)
	for i := range app.directClients {
		app.directClients[i] = buildDirectClient(app, cfg.UpstreamSOCKS5)
	}
	app.refreshV2RayHost()
	return app
}

func verifyPinnedCert(expectedFP string) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("relay presented no certificate")
		}
		if expectedFP == "" {
			return errors.New("relay_cert_sha256 is empty")
		}
		sum := sha256.Sum256(rawCerts[0])
		got := hex.EncodeToString(sum[:])
		if got != expectedFP {
			return fmt.Errorf("relay cert sha256 mismatch: got=%s want=%s", got, expectedFP)
		}
		return nil
	}
}

func (a *ClientApp) Run(ctx context.Context) error {
	return a.run(ctx, nil)
}

func (a *ClientApp) run(ctx context.Context, ready func()) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	stopDet := make(chan struct{})
	defer close(stopDet)
	a.detector.Start(stopDet)

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopDet:
				return
			case <-ticker.C:
				a.refreshV2RayHost()
			}
		}
	}()
	if a.defaultRelay != nil && a.defaultRelay.profile.Default {
		go a.runAutoBroadbandGuard(ctx, stopDet)
	}

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/stats", a.handleStats)
	adminMux.HandleFunc("/reset-stats", a.handleResetStats)
	adminMux.HandleFunc("/mode", a.handleMode)
	adminMux.HandleFunc("/route", a.handleRoute)
	adminMux.HandleFunc("/relay-health", a.handleRelayHealth)
	adminMux.HandleFunc("/", a.handleDashboard)
	adminSrv := &http.Server{
		Addr:              a.cfg.AdminAddr,
		Handler:           adminMux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	adminLn, err := net.Listen("tcp", a.cfg.AdminAddr)
	if err != nil {
		return fmt.Errorf("admin listen %s: %w", a.cfg.AdminAddr, err)
	}
	defer adminLn.Close()
	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("proxy listen %s: %w", a.cfg.ListenAddr, err)
	}
	defer ln.Close()
	defer adminSrv.Close()
	go func() {
		if err := adminSrv.Serve(adminLn); err != nil && err != http.ErrServerClosed {
			log.Printf("tokzip-client admin server error: %v", err)
			stop()
		}
	}()

	if ready != nil && ctx.Err() == nil {
		ready()
	}
	effMode, selRelay := a.selectRoute(a.detector.Status())
	selName := ""
	if selRelay != nil {
		selName = selRelay.profile.Name
	}
	upstreamDesc := "socks5://" + a.cfg.UpstreamSOCKS5
	if isDirectUpstream(a.cfg.UpstreamSOCKS5) {
		upstreamDesc = "direct"
	}
	log.Printf("tokzip-client %s listening on %s (admin=%s upstream=%s relays=%d activeRelay=%q proxyHost=%q mode=%s minBytes=%d fastConns=%d bulkConns=%d domains=%d)",
		Version, a.cfg.ListenAddr, a.cfg.AdminAddr, upstreamDesc, len(a.relays), selName, a.activeProxyHost(), effMode, a.cfg.BroadbandMinBytes, a.cfg.RelayFastConns, a.cfg.RelayBulkConns, len(a.allowedDomains.List()))

	stopAccept := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stopAccept()

	var wg sync.WaitGroup
	var acceptErr error
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				acceptErr = err
				stop()
			}
			break
		}
		wg.Add(1)
		go func(conn net.Conn) {
			defer wg.Done()
			a.handleConn(ctx, conn)
		}(c)
	}
	defer a.closeIdleConnections()
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := adminSrv.Shutdown(shutdown); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return acceptErr
	case <-shutdown.Done():
		return shutdown.Err()
	}
}

func (a *ClientApp) handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	limit := DefaultStatsRecentLimit
	if limStr := strings.TrimSpace(r.URL.Query().Get("limit")); limStr != "" {
		if strings.EqualFold(limStr, "all") {
			limit = MaxHistoryEntries
		} else if parsed, err := strconv.Atoi(limStr); err == nil && parsed > 0 {
			limit = min(parsed, MaxHistoryEntries)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.statsSnapshot(limit))
}

func (a *ClientApp) imageSlimActiveForMode(effMode netdetect.Mode) bool {
	if !a.cfg.ImageSlimEnabled {
		return false
	}
	return effMode == netdetect.ModeSatellite || (effMode == netdetect.ModeBroadbandDedup && a.cfg.ImageSlimBroadband)
}

func (a *ClientApp) fallbackRelayFor(primary *relayRuntime, effMode netdetect.Mode, now time.Time) *relayRuntime {
	eligible := func(cand *relayRuntime) bool {
		if cand == nil || cand == primary || !cand.profile.Default || cand.profile.NodeBound || cand.isCircuitOpen(now) {
			return false
		}
		if effMode == netdetect.ModeBroadbandDedup && !cand.profile.BroadbandDedup {
			return false
		}
		return true
	}
	if eligible(a.defaultRelay) {
		return a.defaultRelay
	}
	for _, cand := range a.relays {
		if eligible(cand) {
			return cand
		}
	}
	return nil
}

func (a *ClientApp) resolveOperationalRelay(effMode netdetect.Mode, primary *relayRuntime, now time.Time) (*relayRuntime, bool) {
	if primary == nil {
		return nil, false
	}
	if !primary.isCircuitOpen(now) {
		return primary, false
	}
	if fb := a.fallbackRelayFor(primary, effMode, now); fb != nil {
		return fb, true
	}
	return nil, false
}

func (a *ClientApp) statsSnapshot(limit int) map[string]any {
	st := a.detector.Status()
	now := time.Now()
	rs := a.regionDirectState(st, now)
	effMode, selRelay := a.selectRouteWithState(st, rs)
	opRelay, usedFallback := a.resolveOperationalRelay(effMode, selRelay, now)
	proxyHost := a.activeProxyHost()
	activeRelayName := ""
	relayDial := ""
	var fallbackEnabled, fallbackActive bool
	cbRemaining := int64(0)
	targetRelay := opRelay
	if targetRelay == nil {
		targetRelay = selRelay
	}
	if targetRelay != nil {
		activeRelayName = targetRelay.profile.Name
		if isDirectUpstream(a.cfg.UpstreamSOCKS5) {
			relayDial = "direct"
			fallbackEnabled = false
		} else {
			relayDial = "socks5"
			if a.relayShouldDialDirectFromState(targetRelay.profile, rs) {
				relayDial = "direct"
			}
			fallbackEnabled = a.cfg.RegionAutoDirect || targetRelay.profile.SOCKS5Fallback
		}
		fallbackActive = fallbackEnabled && relayDial == "direct" && targetRelay.viaFallback.Load()
		if opRelay == nil {
			if rem := time.Unix(0, selRelay.circuitUntil.Load()).Sub(now); rem > 0 {
				cbRemaining = int64((rem + time.Second - 1) / time.Second)
			}
		}
	}
	raw := a.totalRawBytes.Load()
	wire := a.totalWireBytes.Load()
	savedBytes := max0(raw - wire)
	var ratio float64
	if raw > 0 {
		ratio = float64(savedBytes) * 100.0 / float64(raw)
	}
	infRaw := a.infRawBytes.Load()
	infWire := a.infWireBytes.Load()
	infSaved := max0(infRaw - infWire)
	var infRatio float64
	if infRaw > 0 {
		infRatio = float64(infSaved) * 100.0 / float64(infRaw)
	}
	wRaw := a.warmRawBytes.Load()
	wWire := a.warmWireBytes.Load()
	wSaved := max0(wRaw - wWire)
	var warmSavedPct float64
	if wRaw > 0 {
		warmSavedPct = float64(wSaved) * 100.0 / float64(wRaw)
	}
	dRaw := a.downRawBytes.Load()
	dWire := a.downWireBytes.Load()
	dSaved := max0(dRaw - dWire)
	var dRatio float64
	if dRaw > 0 {
		dRatio = float64(dSaved) * 100.0 / float64(dRaw)
	}

	hits := a.totalChunksHit.Load()
	news := a.totalChunksNew.Load()
	var chunkHitRate float64
	if hits+news > 0 {
		chunkHitRate = float64(hits) * 100.0 / float64(hits+news)
	}

	var avgTtfbMs float64
	if tCnt := a.ttfbReqs.Load(); tCnt > 0 {
		avgTtfbMs = float64(a.totalTtfbMs.Load()) / float64(tCnt)
	}

	startedAtStr := ""
	uptimeSec := int64(0)
	if !a.startedAt.IsZero() {
		startedAtStr = a.startedAt.Format(time.RFC3339)
		uptimeSec = max0(int64(time.Since(a.startedAt).Seconds()))
	}

	a.histMu.Lock()
	histTotal := len(a.history)
	start := 0
	if histTotal > limit {
		start = histTotal - limit
	}
	histCopy := make([]ReqSummary, histTotal-start)
	copy(histCopy, a.history[start:])
	a.histMu.Unlock()

	statsResetAtStr := ""
	if ts := a.statsResetAt.Load(); ts > 0 {
		statsResetAtStr = time.Unix(0, ts).Format(time.RFC3339)
	}

	var abDegraded bool
	var abReason string
	var abLatency int64
	if a.isAutoBroadbandCandidate(st) {
		abDegraded, abReason, abLatency = a.autoBroadbandSuppressed(now)
	}

	return map[string]any{
		"version":                   2,
		"version_str":               Version,
		"allowed_domains":           a.allowedDomains.List(),
		"upstream_direct":           isDirectUpstream(a.cfg.UpstreamSOCKS5),
		"started_at":                startedAtStr,
		"uptime_sec":                uptimeSec,
		"stats_epoch":               a.statsEpoch.Load(),
		"stats_reset_at":            statsResetAtStr,
		"mode":                      st,
		"effective_mode":            effMode,
		"active_proxy_host":         proxyHost,
		"proxy_detection_enabled":   strings.TrimSpace(a.cfg.V2RayConfigPath) != "",
		"active_relay":              activeRelayName,
		"relay_dial":                relayDial,
		"relay_fallback_enabled":    fallbackEnabled,
		"relay_fallback_active":     fallbackActive,
		"overseas_direct_active":    rs.Active,
		"network_region":            rs.Region,
		"route_override":            rs.Override,
		"route_reason":              rs.Reason,
		"wlan_ssid":                 st.SSID,
		"auto_broadband":            a.cfg.AutoBroadband,
		"auto_broadband_degraded":   abDegraded,
		"auto_broadband_reason":     abReason,
		"auto_broadband_latency_ms": abLatency,
		"broadband_min_bytes":       a.cfg.BroadbandMinBytes,
		"relay_fast_conns":        a.cfg.RelayFastConns,
		"relay_bulk_conns":        a.cfg.RelayBulkConns,
		"relay_healthy":           cbRemaining == 0 && (opRelay != nil || selRelay == nil),
		"circuit_open_rem_sec":    cbRemaining,
		"circuit_failover_active": usedFallback,
		"total_requests":          a.totalReqs.Load(),
		"accelerated_requests":    a.accelReqs.Load(),
		"direct_small_requests":   a.directSmallReqs.Load(),
		"warm_requests":           a.warmReqs.Load(),
		"warm_raw_bytes":          wRaw,
		"warm_wire_bytes":         wWire,
		"warm_saved_percent":      warmSavedPct,
		"inference_requests":      a.infReqs.Load(),
		"inference_raw_bytes":     infRaw,
		"inference_wire_bytes":    infWire,
		"inference_saved_mb":      float64(infSaved) / 1048576.0,
		"inference_saved_percent": infRatio,
		"downlink_raw_bytes":      dRaw,
		"downlink_wire_bytes":     dWire,
		"downlink_saved_percent":  dRatio,
		"fail_open_requests":      a.failOpenReqs.Load(),
		"stream_errors":           a.streamErrors.Load(),
		"uncertain_requests":      a.uncertainReqs.Load(),
		"image_slim_enabled":      a.cfg.ImageSlimEnabled,
		"image_slim_broadband":    a.cfg.ImageSlimBroadband,
		"image_slim_active":       a.imageSlimActiveForMode(effMode),
		"passthrough_conns":       a.passthroughCnt.Load(),
		"passthrough_up_bytes":    a.passthroughUp.Load(),
		"passthrough_down_bytes":  a.passthroughDown.Load(),
		"total_raw_bytes":         raw,
		"total_wire_bytes":        wire,
		"saved_bytes":             savedBytes,
		"saved_mb":                float64(savedBytes) / 1048576.0,
		"saved_percent":           ratio,
		"chunk_hit_percent":       chunkHitRate,
		"recipe_delta_hits":       a.recipeDeltaHit.Load(),
		"header_dedup_hits":       a.headerDedupHit.Load(),
		"slimmed_images":          a.totalSlimImgs.Load(),
		"avg_ttfb_ms":             avgTtfbMs,
		"history_total":           histTotal,
		"recent":                  histCopy,
	}
}

func max0(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func (a *ClientApp) resetLocalStats() {
	a.totalReqs.Store(0)
	a.accelReqs.Store(0)
	a.infReqs.Store(0)
	a.infRawBytes.Store(0)
	a.infWireBytes.Store(0)
	a.directSmallReqs.Store(0)
	a.warmReqs.Store(0)
	a.warmRawBytes.Store(0)
	a.warmWireBytes.Store(0)
	a.totalTtfbMs.Store(0)
	a.ttfbReqs.Store(0)
	a.failOpenReqs.Store(0)
	a.streamErrors.Store(0)
	a.uncertainReqs.Store(0)
	a.passthroughCnt.Store(0)
	a.passthroughUp.Store(0)
	a.passthroughDown.Store(0)
	a.totalRawBytes.Store(0)
	a.totalWireBytes.Store(0)
	a.downRawBytes.Store(0)
	a.downWireBytes.Store(0)
	a.totalSlimImgs.Store(0)
	a.totalChunksHit.Store(0)
	a.totalChunksNew.Store(0)
	a.recipeDeltaHit.Store(0)
	a.headerDedupHit.Store(0)
	a.histMu.Lock()
	a.history = nil
	a.histMu.Unlock()
	a.statsResetAt.Store(time.Now().UnixNano())
	a.statsEpoch.Add(1)
}

func (a *ClientApp) handleResetStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.resetLocalStats()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.statsSnapshot(DefaultStatsRecentLimit))
}

func (a *ClientApp) handleMode(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	setVal := r.URL.Query().Get("set")
	if setVal != "" {
		if err := a.detector.SetOverride(setVal); err != nil {
			http.Error(w, "invalid mode (allowed: auto, satellite, satellite-lossless, metered, broadband-dedup, bypass)", http.StatusBadRequest)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	status := a.detector.Status()
	status.EffectiveMode, _ = a.selectRoute(status)
	_ = json.NewEncoder(w).Encode(status)
}

func (a *ClientApp) handleConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stopClose()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(c)
	targetHost, targetPort, _, err := socks5.AcceptClientProxy(c, br)
	if err != nil {
		return
	}

	_ = c.SetDeadline(time.Time{})
	target := net.JoinHostPort(targetHost, strconv.Itoa(targetPort))
	var peekedPrefix []byte
	if net.ParseIP(targetHost) != nil && targetPort == 443 {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		hello, perr := socks5.PeekClientHelloBytes(br)
		_ = c.SetReadDeadline(time.Time{})
		if perr == nil && len(hello) > 0 {
			peekedPrefix = hello
			if sni := socks5.ExtractSNI(hello); sni != "" {
				targetHost = sni
			}
		}
	}

	effMode, relay := a.selectRoute(a.detector.Status())
	opRelay, _ := a.resolveOperationalRelay(effMode, relay, time.Now())

	if targetPort != 443 || a.ca == nil || !a.allowedDomains.Allows(targetHost) || effMode == netdetect.ModeBypass || opRelay == nil {
		a.passthrough(ctx, c, br, peekedPrefix, target)
		return
	}

	leafCert, err := a.ca.CertForDomain(targetHost)
	if err != nil {
		a.passthrough(ctx, c, br, peekedPrefix, target)
		return
	}

	rc := &prefixConn{Conn: c, r: io.MultiReader(bytes.NewReader(peekedPrefix), br)}
	tlsConn := tls.Server(rc, &tls.Config{
		Certificates: []tls.Certificate{*leafCert},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	handshake, cancel := context.WithTimeout(ctx, 20*time.Second)
	err = tlsConn.HandshakeContext(handshake)
	cancel()
	if err != nil {
		return
	}

	listener := &singleConnListener{conn: tlsConn, done: make(chan struct{})}
	srv := &http.Server{
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       180 * time.Second,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: LocalMITMMaxConcurrentStreams},
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed || state == http.StateHijacked {
				_ = listener.Close()
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.handleInterceptedHTTP(w, r, targetHost)
		}),
	}
	_ = srv.Serve(listener)
}

func (a *ClientApp) handleInterceptedHTTP(w http.ResponseWriter, r *http.Request, targetHost string) {
	t0 := time.Now()
	a.totalReqs.Add(1)
	effMode, primaryRelay := a.selectRoute(a.detector.Status())
	relay, _ := a.resolveOperationalRelay(effMode, primaryRelay, time.Now())
	if r.Body == nil {
		r.Body = http.NoBody
	}
	body := io.Reader(r.Body)
	length := r.ContentLength
	buffered := false
	direct := func(via string, sent int) {
		a.forwardDirect(w, r, targetHost, body, length, buffered, t0, via, effMode, sent)
	}
	// Buffer bodies up to maxRequestBytes synchronously before any early direct
	// path so the server request body reaches EOF before the handler returns.
	// Passing raw r.Body into an async http.Transport writeLoop can race with
	// net/http finishRequest()/keep-alive reads and panic with
	// "invalid concurrent Body.Read call" when upstream fails or replies early.
	directEarly := func(via string) {
		if length > maxRequestBytes {
			direct(via, 0)
			return
		}
		data, err := readForRelay(r.Body, length)
		if err != nil {
			w.Header().Set("Connection", "close")
			r.Close = true
			http.Error(w, "read request body error", http.StatusBadRequest)
			return
		}
		if len(data) > maxRequestBytes {
			body = io.MultiReader(bytes.NewReader(data), r.Body)
			length = -1
			buffered = false
			direct(via, 0)
			return
		}
		body = bytes.NewReader(data)
		length = int64(len(data))
		buffered = true
		direct(via, 0)
	}
	if effMode == netdetect.ModeBypass || relay == nil {
		directEarly("direct-bypass")
		return
	}
	if length > maxRequestBytes {
		direct("direct-oversize", 0)
		return
	}
	encodings := r.Header.Values("Content-Encoding")
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if len(encodings) > 1 || (encoding != "" && encoding != "gzip" && encoding != "identity") {
		directEarly("direct-encoding")
		return
	}
	wireInBody, err := readForRelay(body, length)
	if err != nil {
		w.Header().Set("Connection", "close")
		r.Close = true
		http.Error(w, "read request body error", http.StatusBadRequest)
		return
	}
	if len(wireInBody) > maxRequestBytes {
		body = io.MultiReader(bytes.NewReader(wireInBody), body)
		buffered = false
		direct("direct-oversize", 0)
		return
	}
	body = bytes.NewReader(wireInBody)
	length = int64(len(wireInBody))
	buffered = true
	if effMode == netdetect.ModeBroadbandDedup && len(wireInBody) < a.cfg.BroadbandMinBytes {
		a.directSmallReqs.Add(1)
		direct("direct-small", 0)
		return
	}
	plainBody := wireInBody
	if encoding == "gzip" {
		plainBody, err = decodeUpload(wireInBody)
		if err != nil || len(plainBody) > maxRequestBytes {
			direct("direct-encoding", 0)
			return
		}
	}

	slimImages := a.imageSlimActiveForMode(effMode)
	outURL := *r.URL
	outURL.Scheme = "https"
	outURL.Host = targetHost

	meta := protocol.RelayMeta{
		Method:  r.Method,
		Target:  outURL.String(),
		Headers: protocol.SanitizeRequestHeaders(r.Header),
	}

	prep, err := protocol.PreparePayload(meta, plainBody, slimImages, a.slimCache)
	plainBody = nil
	if err != nil {
		direct("direct-prep-err", 0)
		return
	}

	result, err := postRelayWithHeal(r.Context(), relay, prep)
	if r.Context().Err() != nil {
		prep = nil
		if result.response != nil {
			_ = result.response.Body.Close()
		}
		return
	}
	totalWireSent := result.stats.WireBytes
	if err != nil && errors.Is(err, errNotSubmitted) {
		relay.recordConnectFailure(time.Now())
		if fb := a.fallbackRelayFor(relay, effMode, time.Now()); fb != nil {
			fbRes, fbErr := postRelayWithHeal(r.Context(), fb, prep)
			prep = nil
			if r.Context().Err() != nil {
				if fbRes.response != nil {
					_ = fbRes.response.Body.Close()
				}
				return
			}
			totalWireSent += fbRes.stats.WireBytes
			if fbErr == nil {
				relay = fb
				result = fbRes
				result.stats.WireBytes = totalWireSent
				err = nil
			} else if errors.Is(fbErr, errNotSubmitted) {
				fb.recordConnectFailure(time.Now())
				a.failOpenReqs.Add(1)
				direct("fail-open", totalWireSent)
				return
			} else {
				relay = fb
				result = fbRes
				result.stats.WireBytes = totalWireSent
				err = fbErr
			}
		} else {
			prep = nil
			a.failOpenReqs.Add(1)
			direct("fail-open", totalWireSent)
			return
		}
	}
	prep = nil
	if err == nil {
		if result.bypass != "" {
			if result.bypass != "direct-enc-err" {
				relay.recordSuccess()
			}
			direct(result.bypass, totalWireSent)
			return
		}
		if isRelayRuntimeErrorStatus(result.response) {
			log.Printf("[RELAY-5XX] relay=%s mode=%s status=%d elapsed=%dms",
				relay.profile.Name, effMode, result.response.StatusCode, time.Since(t0).Milliseconds())
			if effMode == netdetect.ModeBroadbandDedup {
				if relay.recordRuntimeFailure(time.Now()) {
					log.Printf("[CIRCUIT] relay=%s opened for %s after %d runtime failures",
						relay.profile.Name, RelayRuntimeCircuitOpenDuration, RelayRuntimeFailureThreshold)
					a.wakeAutoBroadbandGuard()
				}
			}
		} else {
			relay.recordSuccess()
		}
	}
	if err != nil {
		rawLen := len(wireInBody)
		wireInBody = nil
		body = nil
		log.Printf("[RELAY-ERR] relay=%s mode=%s lane=%s raw=%d wire=%d elapsed=%dms err=%s",
			relay.profile.Name, effMode, result.lane, rawLen, totalWireSent, time.Since(t0).Milliseconds(),
			sanitizeRelayErr(err, relay.profile.RelayPSK, relay.profile.RelayCertSHA256))
		if effMode == netdetect.ModeBroadbandDedup {
			if relay.recordRuntimeFailure(time.Now()) {
				log.Printf("[CIRCUIT] relay=%s opened for %s after %d runtime failures",
					relay.profile.Name, RelayRuntimeCircuitOpenDuration, RelayRuntimeFailureThreshold)
				a.wakeAutoBroadbandGuard()
			}
		}
		a.uncertainReqs.Add(1)
		a.totalRawBytes.Add(length)
		a.totalWireBytes.Add(int64(totalWireSent))
		a.recordHistory(ReqSummary{
			Time: time.Now().Format("15:04:05"), Path: r.URL.Path, Mode: string(effMode),
			RawBytes: rawLen, WireBytes: totalWireSent, Lane: result.lane,
			Via: "relay:" + relay.profile.Name, Status: http.StatusBadGateway,
			Error: "outcome-unknown", ElapsedMs: time.Since(t0).Milliseconds(),
		})
		http.Error(w, "relay response lost; upstream outcome unknown, request not replayed", http.StatusBadGateway)
		return
	}
	rawLen := len(wireInBody)
	wireInBody = nil
	body = nil
	resp, finalStats := result.response, result.stats
	defer resp.Body.Close()

	ttfbMs := max0(time.Since(t0).Milliseconds())
	a.totalTtfbMs.Add(ttfbMs)
	a.ttfbReqs.Add(1)

	stream := forwardResponse(w, resp, r.Method, true)
	if stream.err == nil && resp.StatusCode < 400 {
		a.accelReqs.Add(1)
	}
	a.totalRawBytes.Add(int64(rawLen))
	a.totalWireBytes.Add(int64(totalWireSent))
	if rawLen > 0 && finalStats.ReusedChunks > 0 && totalWireSent < rawLen {
		a.warmReqs.Add(1)
		a.warmRawBytes.Add(int64(rawLen))
		a.warmWireBytes.Add(int64(totalWireSent))
	}
	if isInferenceRequest(r.URL.Path, rawLen) {
		a.infReqs.Add(1)
		a.infRawBytes.Add(int64(rawLen))
		a.infWireBytes.Add(int64(totalWireSent))
	}
	a.totalSlimImgs.Add(int64(finalStats.SlimmedImgs))
	a.totalChunksHit.Add(int64(finalStats.ReusedChunks))
	a.totalChunksNew.Add(int64(finalStats.NewChunks))
	if finalStats.RecipeDeltaHit {
		a.recipeDeltaHit.Add(1)
	}
	if finalStats.HeaderDedupHit {
		a.headerDedupHit.Add(1)
	}

	dWire, dRaw := stream.wire, stream.raw
	a.downRawBytes.Add(dRaw)
	a.downWireBytes.Add(dWire)

	savedBytes := int(max0(int64(rawLen - totalWireSent)))
	savedRatio := 0.0
	if rawLen > 0 {
		savedRatio = float64(savedBytes) * 100.0 / float64(rawLen)
	}
	downSavedRatio := 0.0
	if dRaw > 0 {
		downSavedRatio = float64(max0(dRaw-dWire)) * 100.0 / float64(dRaw)
	}
	a.recordHistory(ReqSummary{
		Time:           time.Now().Format("15:04:05"),
		Path:           r.URL.Path,
		Mode:           string(effMode),
		RawBytes:       rawLen,
		WireBytes:      totalWireSent,
		SavedBytes:     savedBytes,
		SavedRatio:     savedRatio,
		ReusedChunks:   finalStats.ReusedChunks,
		NewChunks:      finalStats.NewChunks,
		SlimmedImgs:    finalStats.SlimmedImgs,
		RecipeDeltaHit: finalStats.RecipeDeltaHit,
		HeaderDedupHit: finalStats.HeaderDedupHit,
		Lane:           result.lane,
		Status:         stream.status,
		Error:          stream.reason(),
		TtfbMs:         ttfbMs,
		ElapsedMs:      max0(time.Since(t0).Milliseconds()),
		DownRawBytes:   dRaw,
		DownWireBytes:  dWire,
		DownSavedRatio: downSavedRatio,
		Via:            "relay:" + relay.profile.Name,
	})
	a.finishStream(stream)
}

func (a *ClientApp) forwardDirect(w http.ResponseWriter, r *http.Request, targetHost string, body io.Reader, length int64, buffered bool, t0 time.Time, via string, effMode netdetect.Mode, relayBytes int) {
	outURL := *r.URL
	outURL.Scheme = "https"
	outURL.Host = targetHost
	upload := &countingReader{source: body}
	var guard *streamBodyGuard
	var bodyReader io.Reader = upload
	if length == 0 {
		bodyReader = nil
	} else {
		if !buffered {
			guard = newStreamBodyGuard(body)
			upload = &countingReader{source: guard}
			bodyReader = upload
			w.Header().Set("Connection", "close")
			r.Close = true
			defer func() {
				if upload.eof.Load() || (length > 0 && upload.read.Load() >= length) {
					guard.Detach()
				} else {
					guard.Abort(http.NewResponseController(w))
				}
			}()
		} else {
			bodyReader = upload
		}
		_ = http.NewResponseController(w).EnableFullDuplex()
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), bodyReader)
	if err != nil {
		http.Error(w, "cannot construct upstream request", http.StatusBadGateway)
		return
	}
	for k, vv := range r.Header {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Proxy-Connection") ||
			strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") || strings.EqualFold(k, "Expect") {
			continue
		}
		for _, v := range vv {
			outReq.Header.Add(k, v)
		}
	}
	outReq.ContentLength = length
	directClient := a.nextDirectClient()
	if directClient == nil {
		http.Error(w, "direct client not initialized", http.StatusBadGateway)
		return
	}
	resp, err := directClient.Do(outReq)
	if err != nil {
		uploaded := upload.read.Load()
		wireBytes := uploaded + int64(relayBytes)
		a.totalRawBytes.Add(uploaded)
		a.totalWireBytes.Add(wireBytes)
		reason, status := "upstream-failed", http.StatusBadGateway
		if r.Context().Err() != nil {
			reason, status = "canceled", 0
		} else if uploaded > 0 && (length < 0 || uploaded >= length) {
			a.uncertainReqs.Add(1)
			reason = "outcome-unknown"
		}
		a.recordHistory(ReqSummary{
			Time: time.Now().Format("15:04:05"), Path: r.URL.Path, Mode: string(effMode),
			RawBytes: int(uploaded), WireBytes: int(wireBytes), Via: via, Status: status,
			Error: reason, ElapsedMs: time.Since(t0).Milliseconds(),
		})
		if status != 0 {
			log.Printf("[DIRECT] %s failed (%s, %dms): %v", via, reason, time.Since(t0).Milliseconds(), err)
			http.Error(w, "upstream request failed; request not replayed", status)
		}
		return
	}
	defer resp.Body.Close()

	ttfbMs := max0(time.Since(t0).Milliseconds())
	a.totalTtfbMs.Add(ttfbMs)
	a.ttfbReqs.Add(1)

	stream := forwardResponse(w, resp, r.Method, false)
	rawBytes := upload.read.Load()
	wireBytes := rawBytes + int64(relayBytes)
	a.totalRawBytes.Add(rawBytes)
	a.totalWireBytes.Add(wireBytes)
	a.downRawBytes.Add(stream.raw)
	a.downWireBytes.Add(stream.wire)
	a.recordHistory(ReqSummary{
		Time:           time.Now().Format("15:04:05"),
		Path:           r.URL.Path,
		Mode:           string(effMode),
		RawBytes:       int(rawBytes),
		WireBytes:      int(wireBytes),
		SavedBytes:     0,
		SavedRatio:     0,
		Status:         stream.status,
		Error:          stream.reason(),
		TtfbMs:         ttfbMs,
		ElapsedMs:      max0(time.Since(t0).Milliseconds()),
		DownRawBytes:   stream.raw,
		DownWireBytes:  stream.wire,
		DownSavedRatio: 0,
		Via:            via,
	})
	a.finishStream(stream)
}

func extractV2RayProxyHost(data []byte) string {
	var parsed struct {
		Outbounds []struct {
			Tag      string `json:"tag"`
			Server   string `json:"server"`
			Settings struct {
				Address string `json:"address"`
				VNext   []struct {
					Address string `json:"address"`
				} `json:"vnext"`
				Servers []struct {
					Address string `json:"address"`
				} `json:"servers"`
			} `json:"settings"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return ""
	}
	for _, ob := range parsed.Outbounds {
		if !strings.EqualFold(strings.TrimSpace(ob.Tag), "proxy") {
			continue
		}
		addr := ob.Settings.Address
		if addr == "" && len(ob.Settings.VNext) > 0 {
			addr = ob.Settings.VNext[0].Address
		}
		if addr == "" && len(ob.Settings.Servers) > 0 {
			addr = ob.Settings.Servers[0].Address
		}
		if addr == "" {
			addr = ob.Server
		}
		return strings.ToLower(strings.TrimSpace(addr))
	}
	return ""
}

func (a *ClientApp) activeProxyHost() string {
	a.v2rayHostMu.RLock()
	defer a.v2rayHostMu.RUnlock()
	return a.activeProxy
}

func (a *ClientApp) setActiveProxyHost(host string) {
	norm := strings.ToLower(strings.TrimSpace(host))
	a.v2rayHostMu.Lock()
	old := a.activeProxy
	a.activeProxy = norm
	a.v2rayHostMu.Unlock()
	if old != norm {
		for _, rt := range a.relays {
			rt.clearDirectCooldown()
		}
		log.Printf("[ROUTE] tokzip-client active proxy host changed: %q -> %q", old, norm)
		a.wakeAutoBroadbandGuard()
	}
}

func (a *ClientApp) refreshV2RayHost() {
	path := strings.TrimSpace(a.cfg.V2RayConfigPath)
	if path == "" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	a.v2rayHostMu.RLock()
	unchanged := st.ModTime().Equal(a.v2rayLastMod) && st.Size() == a.v2rayLastSize
	a.v2rayHostMu.RUnlock()
	if unchanged {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	host := extractV2RayProxyHost(data)
	a.v2rayHostMu.Lock()
	old := a.activeProxy
	hadPrev := !a.v2rayLastMod.IsZero()
	a.v2rayLastMod = st.ModTime()
	a.v2rayLastSize = st.Size()
	a.activeProxy = host
	a.v2rayHostMu.Unlock()
	if hadPrev {
		a.closeIdleConnections()
	}
	if old != host {
		log.Printf("[ROUTE] tokzip-client active proxy host updated from %s: %q -> %q", path, old, host)
		a.wakeAutoBroadbandGuard()
	} else if hadPrev {
		log.Printf("[ROUTE] tokzip-client detected v2ray config reload on %q; flushed idle connections", host)
	}
}

func (relay *relayRuntime) matchesHost(host string) bool {
	if relay == nil {
		return false
	}
	norm := strings.ToLower(strings.TrimSpace(host))
	if norm == "" {
		return false
	}
	for _, mh := range relay.profile.MatchHosts {
		if strings.EqualFold(strings.TrimSpace(mh), norm) {
			return true
		}
	}
	return false
}

func (a *ClientApp) matchRelayByHost(host string) *relayRuntime {
	for _, rt := range a.relays {
		if rt.matchesHost(host) {
			return rt
		}
	}
	return nil
}

func (a *ClientApp) wakeAutoBroadbandGuard() {
	if a.guardWakeup == nil {
		return
	}
	select {
	case a.guardWakeup <- struct{}{}:
	default:
	}
}

func (a *ClientApp) isAutoBroadbandCandidate(st netdetect.Status) bool {
	return a.cfg.AutoBroadband &&
		!a.hubPaused.Load() &&
		strings.EqualFold(strings.TrimSpace(st.Override), "auto") &&
		st.EffectiveMode == netdetect.ModeBypass &&
		a.matchRelayByHost(a.activeProxyHost()) == nil &&
		a.defaultRelay != nil &&
		a.defaultRelay.profile.Default &&
		a.defaultRelay.profile.BroadbandDedup
}

func (a *ClientApp) autoBroadbandSuppressed(now time.Time) (bool, string, int64) {
	a.autoGuardMu.Lock()
	defer a.autoGuardMu.Unlock()
	if !a.autoGuard.degraded {
		return false, "", a.autoGuard.lastLatencyMs
	}
	if !a.autoGuard.lastChecked.IsZero() && now.Sub(a.autoGuard.lastChecked) > AutoBroadbandDegradeTTL {
		a.autoGuard.degraded = false
		a.autoGuard.badStreak = 0
		a.autoGuard.goodStreak = 0
		a.autoGuard.reason = ""
		return false, "", a.autoGuard.lastLatencyMs
	}
	return true, a.autoGuard.reason, a.autoGuard.lastLatencyMs
}

func (a *ClientApp) observeAutoBroadbandHealth(relay *relayRuntime, item RelayHealthItem, now time.Time) {
	if relay == nil || item.Skipped {
		return
	}
	bad := !item.OK || item.LatencyMs >= AutoBroadbandDegradeLatencyMs
	good := item.OK && item.LatencyMs <= AutoBroadbandRecoverLatencyMs
	var reasonText string
	if !item.OK {
		reasonText = fmt.Sprintf("默认中继 %s 探测异常，已自动旁路，恢复后自动切回", relay.profile.Name)
	} else {
		reasonText = fmt.Sprintf("默认中继 %s 延迟偏高 (%dms)，已自动旁路，恢复后自动切回", relay.profile.Name, item.LatencyMs)
	}

	a.autoGuardMu.Lock()
	defer a.autoGuardMu.Unlock()
	a.autoGuard.lastChecked = now
	if item.OK {
		a.autoGuard.lastLatencyMs = item.LatencyMs
	} else {
		a.autoGuard.lastLatencyMs = 0
	}
	switch {
	case bad:
		a.autoGuard.goodStreak = 0
		a.autoGuard.badStreak++
		if !a.autoGuard.degraded && a.autoGuard.badStreak >= AutoBroadbandDegradeStreak {
			a.autoGuard.degraded = true
			a.autoGuard.reason = reasonText
			log.Printf("[AUTO-BROADBAND] %s", reasonText)
		} else if a.autoGuard.degraded {
			a.autoGuard.reason = reasonText
		}
	case good:
		a.autoGuard.badStreak = 0
		a.autoGuard.goodStreak++
		if a.autoGuard.degraded && a.autoGuard.goodStreak >= AutoBroadbandRecoverStreak {
			a.autoGuard.degraded = false
			a.autoGuard.reason = ""
			log.Printf("[AUTO-BROADBAND] 默认中继 %s 已恢复 (%dms)，自动切回宽带去重", relay.profile.Name, item.LatencyMs)
		}
	default:
		a.autoGuard.badStreak = 0
		a.autoGuard.goodStreak = 0
	}
}

func (a *ClientApp) runAutoBroadbandGuard(ctx context.Context, stop <-chan struct{}) {
	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	scheduleRetry := func(wait time.Duration) {
		if wait <= 0 {
			wait = AutoBroadbandMinProbeGap
		}
		if retryTimer == nil {
			retryTimer = time.NewTimer(wait)
		} else {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer.Reset(wait)
		}
		retryCh = retryTimer.C
	}
	stopRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryCh = nil
		}
	}
	defer func() {
		if retryTimer != nil {
			retryTimer.Stop()
		}
	}()

	probeOnce := func(wakeReason string) {
		st := a.detector.Status()
		isCandidate := a.isAutoBroadbandCandidate(st)
		now := time.Now()
		circuitOpen := a.defaultRelay != nil && a.defaultRelay.isCircuitOpen(now)
		if !isCandidate && !circuitOpen {
			stopRetry()
			return
		}
		a.autoGuardMu.Lock()
		var last time.Time
		if circuitOpen && wakeReason != "ticker" {
			last = a.autoGuard.lastCircuitProbe
		} else if isCandidate {
			last = a.autoGuard.lastChecked
		} else {
			last = a.autoGuard.lastCircuitProbe
		}
		elapsed := now.Sub(last)
		tooSoon := !last.IsZero() && elapsed < AutoBroadbandMinProbeGap
		a.autoGuardMu.Unlock()
		if tooSoon {
			if circuitOpen {
				scheduleRetry(AutoBroadbandMinProbeGap - elapsed)
			}
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, AutoBroadbandProbeTimeout)
		item := a.probeOneRelayHealth(probeCtx, 0, a.defaultRelay)
		cancel()
		if ctx.Err() != nil {
			return
		}
		now = time.Now()
		stillOpen := a.defaultRelay != nil && a.defaultRelay.isCircuitOpen(now)
		if circuitOpen {
			a.autoGuardMu.Lock()
			a.autoGuard.lastCircuitProbe = now
			a.autoGuardMu.Unlock()
		}
		if a.isAutoBroadbandCandidate(a.detector.Status()) {
			a.observeAutoBroadbandHealth(a.defaultRelay, item, now)
		}
		if stillOpen {
			scheduleRetry(AutoBroadbandMinProbeGap)
		} else {
			stopRetry()
		}
	}

	initial := time.NewTimer(2 * time.Second)
	defer initial.Stop()
	ticker := time.NewTicker(AutoBroadbandProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-initial.C:
			probeOnce("initial")
		case <-ticker.C:
			probeOnce("ticker")
		case <-retryCh:
			retryCh = nil
			probeOnce("retry")
		case <-a.guardWakeup:
			probeOnce("wakeup")
		}
	}
}

func (a *ClientApp) selectRoute(base netdetect.Status) (netdetect.Mode, *relayRuntime) {
	return a.selectRouteWithState(base, a.regionDirectState(base, time.Now()))
}

func (a *ClientApp) selectRouteWithState(base netdetect.Status, rs RouteState) (netdetect.Mode, *relayRuntime) {
	wcost := strings.TrimSpace(base.WlanCost)
	a.routeSigMu.Lock()
	costBucket := a.lastCostBucket
	switch {
	case strings.EqualFold(wcost, "Fixed"):
		costBucket = "fixed"
	case wcost == "" || strings.EqualFold(wcost, "Unknown"):
		if costBucket == "" {
			costBucket = "normal"
		}
	default:
		costBucket = "normal"
	}
	ssidNorm := a.lastSSIDNorm
	if trimmed := strings.ToLower(strings.TrimSpace(base.SSID)); trimmed != "" {
		ssidNorm = trimmed
	}
	a.lastCostBucket = costBucket
	a.lastSSIDNorm = ssidNorm
	sig := fmt.Sprintf("%s|%s|%s|%t", base.EffectiveMode, costBucket, ssidNorm, rs.Active)
	prevSig := a.lastSig
	a.lastSig = sig
	prevDirectInit := a.lastRouteDirectInit
	prevDirect := a.lastRouteDirect
	a.lastRouteDirectInit = true
	a.lastRouteDirect = rs.Active
	a.routeSigMu.Unlock()
	if prevDirectInit && prevDirect != rs.Active {
		log.Printf("[ROUTE] region direct transitioned: %t -> %t (reason=%s region=%q ssid=%q override=%s)",
			prevDirect, rs.Active, rs.Reason, rs.Region, rs.SSID, rs.Override)
	}
	if prevSig != "" && prevSig != sig {
		a.closeIdleConnections()
	}
	if a.hubPaused.Load() || strings.EqualFold(strings.TrimSpace(base.Override), string(netdetect.ModeBypass)) {
		return netdetect.ModeBypass, nil
	}
	matched := a.matchRelayByHost(a.activeProxyHost())

	pickOrDefault := func() *relayRuntime {
		if matched != nil {
			return matched
		}
		return a.defaultRelay
	}

	if strings.EqualFold(strings.TrimSpace(base.Override), string(netdetect.ModeBroadbandDedup)) {
		r := pickOrDefault()
		if r == nil {
			return netdetect.ModeBypass, nil
		}
		return netdetect.ModeBroadbandDedup, r
	}

	switch base.EffectiveMode {
	case netdetect.ModeSatellite, netdetect.ModeSatelliteLossless, netdetect.ModeMetered:
		r := pickOrDefault()
		if r == nil {
			return netdetect.ModeBypass, nil
		}
		return base.EffectiveMode, r
	}

	if matched != nil && matched.profile.BroadbandDedup {
		return netdetect.ModeBroadbandDedup, matched
	}
	if matched == nil && a.cfg.AutoBroadband && base.EffectiveMode == netdetect.ModeBypass && strings.EqualFold(strings.TrimSpace(base.Override), "auto") {
		if relay := a.defaultRelay; relay != nil && relay.profile.Default && relay.profile.BroadbandDedup {
			if suppressed, _, _ := a.autoBroadbandSuppressed(time.Now()); !suppressed {
				return netdetect.ModeBroadbandDedup, relay
			}
		}
	}
	return netdetect.ModeBypass, nil
}

func (a *ClientApp) recordHistory(s ReqSummary) {
	a.histMu.Lock()
	defer a.histMu.Unlock()
	a.history = append(a.history, s)
	if len(a.history) > MaxHistoryEntries {
		copy(a.history, a.history[len(a.history)-MaxHistoryEntries:])
		a.history = a.history[:MaxHistoryEntries]
	}
}

type tunnelWriter struct {
	destination io.Writer
	count       *atomic.Int64
}

func (writer tunnelWriter) Write(data []byte) (int, error) {
	written, err := writer.destination.Write(data)
	writer.count.Add(int64(written))
	return written, err
}

func (a *ClientApp) passthrough(parent context.Context, c net.Conn, br *bufio.Reader, prefix []byte, target string) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	up, err := a.dialPassthrough(ctx, target)
	cancel()
	if err != nil {
		return
	}
	defer up.Close()
	a.passthroughCnt.Add(1)
	stopClose := context.AfterFunc(parent, func() { _ = up.Close() })
	defer stopClose()
	errc := make(chan error, 2)
	copyHalf := func(dst net.Conn, src io.Reader, count *atomic.Int64) {
		_, copyErr := io.Copy(tunnelWriter{dst, count}, src)
		if copyErr == nil {
			if writer, ok := dst.(interface{ CloseWrite() error }); ok {
				copyErr = writer.CloseWrite()
			}
		}
		errc <- copyErr
	}
	go copyHalf(up, io.MultiReader(bytes.NewReader(prefix), br), &a.passthroughUp)
	go copyHalf(c, up, &a.passthroughDown)
	if err := <-errc; err != nil {
		return
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-errc:
	case <-parent.Done():
	case <-timer.C:
	}
}

type prefixConn struct {
	net.Conn
	r io.Reader
}

func (p *prefixConn) Read(b []byte) (int, error) {
	return p.r.Read(b)
}

type singleConnListener struct {
	conn      net.Conn
	once      sync.Once
	closeOnce sync.Once
	done      chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() {
		c = l.conn
	})
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return l.conn.LocalAddr()
}
