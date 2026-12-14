package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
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
	FastLaneMaxFrameBytes    = 32 * 1024
	DefaultBroadbandMinBytes = 65536
	MaxHistoryEntries        = 200
	DefaultStatsRecentLimit  = 10
)

type RelayProfile struct {
	Name            string   `json:"name"`
	MatchHosts      []string `json:"match_hosts"`
	RelayURL        string   `json:"relay_url"`
	RelayPSK        string   `json:"relay_psk"`
	RelayCertSHA256 string   `json:"relay_cert_sha256"`
	BroadbandDedup  bool     `json:"broadband_dedup"`
	DirectRelay     bool     `json:"direct_relay,omitempty"`
	Default         bool     `json:"default,omitempty"`
}

type Config struct {
	ListenAddr        string         `json:"listen_addr"`
	AdminAddr         string         `json:"admin_addr"`
	UpstreamSOCKS5    string         `json:"upstream_socks5"`
	RelayURL          string         `json:"relay_url"`
	RelayPSK          string         `json:"relay_psk"`
	RelayCertSHA256   string         `json:"relay_cert_sha256"`
	TargetDomains     []string       `json:"target_domains,omitempty"`
	CertDir           string         `json:"cert_dir,omitempty"`
	ImageSlimEnabled  bool           `json:"image_slim_enabled"`
	DirectRelay       bool           `json:"direct_relay"`
	OverridePath      string         `json:"override_path"`
	V2RayConfigPath   string         `json:"v2ray_config_path,omitempty"`
	BroadbandMinBytes int            `json:"broadband_min_bytes,omitempty"`
	Relays            []RelayProfile `json:"relays,omitempty"`
}

type relayRuntime struct {
	profile      RelayProfile
	known        *protocol.KnownSet
	knownRecipes *protocol.RecipeCache
	fastClient   *http.Client
	bulkClient   *http.Client
	circuitUntil atomic.Int64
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
}

type ClientApp struct {
	cfg             Config
	ca              *certs.CA
	allowedDomains  *certs.DomainAllowlist
	detector        *netdetect.Detector
	relays          []*relayRuntime
	defaultRelay    *relayRuntime
	slimCache       *protocol.SlimCache
	directClient    *http.Client
	v2rayHostMu     sync.RWMutex
	activeProxy     string
	v2rayLastMod    time.Time
	v2rayLastSize   int64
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
	passthroughCnt  atomic.Int64
	totalRawBytes   atomic.Int64
	totalWireBytes  atomic.Int64
	downRawBytes    atomic.Int64
	downWireBytes   atomic.Int64
	totalSlimImgs   atomic.Int64
	totalChunksHit  atomic.Int64
	totalChunksNew  atomic.Int64
	recipeDeltaHit  atomic.Int64
	headerDedupHit  atomic.Int64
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

func tryReadConfig(path string) (Config, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, false
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return Config{}, false
	}
	return cfg, true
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
	cfgPath := flag.String("config", defaultConfigPath(), "Path to config.json")
	logPath := flag.String("log", defaultLogPath(), "Log file path (- for stderr)")
	certDirFlag := flag.String("cert-dir", "", "CA certificate directory")
	genCA := flag.Bool("gen-ca", false, "Generate local Name-Constrained CA (ca.cer, ca.key) and exit")
	domainsFlag := flag.String("domains", "", "Comma-separated domains for -gen-ca (default: config target_domains or built-in defaults)")
	nonCritical := flag.Bool("non-critical", false, "Mark X.509 Name Constraints non-critical when generating CA")
	verifyCA := flag.Bool("verify-ca", false, "Verify OS trust store trusts local CA and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("tokzip-client %s\n", Version)
		return
	}

	if *genCA {
		optCfg, hasCfg := tryReadConfig(*cfgPath)
		certDir, err := resolveCertDir(*certDirFlag, optCfg.CertDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tokzip-client: resolve cert dir failed: %v\n", err)
			os.Exit(1)
		}
		var domains []string
		if raw := strings.TrimSpace(*domainsFlag); raw != "" {
			domains = strings.Split(raw, ",")
		} else if hasCfg && len(optCfg.TargetDomains) > 0 {
			domains = optCfg.TargetDomains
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
		optCfg, _ := tryReadConfig(*cfgPath)
		certDir, err := resolveCertDir(*certDirFlag, optCfg.CertDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tokzip-client: resolve cert dir failed: %v\n", err)
			os.Exit(1)
		}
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

	if lf := setupLogFile(*logPath); lf != nil {
		defer lf.Close()
	}

	b, err := os.ReadFile(*cfgPath)
	if err != nil {
		log.Fatalf("tokzip-client: read config %s: %v", *cfgPath, err)
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		log.Fatalf("tokzip-client: parse config: %v", err)
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:10828"
	}
	if cfg.AdminAddr == "" {
		cfg.AdminAddr = "127.0.0.1:10829"
	}
	cfg.UpstreamSOCKS5 = resolveUpstreamSOCKS5(cfg)

	certDir, err := resolveCertDir(*certDirFlag, cfg.CertDir)
	if err != nil {
		log.Fatalf("tokzip-client: certDir: %v", err)
	}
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

func buildRelayClient(prof RelayProfile, upstreamSOCKS5 string) *http.Client {
	expectedFP := strings.ToLower(strings.TrimSpace(prof.RelayCertSHA256))
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:            tls.VersionTLS13,
			InsecureSkipVerify:    true, // Verified explicitly via pinned SHA-256 leaf fingerprint
			VerifyPeerCertificate: verifyPinnedCert(expectedFP),
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	if prof.DirectRelay || isDirectUpstream(upstreamSOCKS5) {
		tr.DialContext = (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	} else {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5.Dial(ctx, upstreamSOCKS5, addr)
		}
	}
	return &http.Client{Transport: tr}
}

func NewClientApp(cfg Config, ca *certs.CA) *ClientApp {
	cfg.UpstreamSOCKS5 = resolveUpstreamSOCKS5(cfg)
	if cfg.BroadbandMinBytes <= 0 {
		cfg.BroadbandMinBytes = DefaultBroadbandMinBytes
	}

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
		startedAt:      time.Now(),
	}

	for _, prof := range profiles {
		rt := &relayRuntime{
			profile:      prof,
			known:        protocol.NewKnownSet(131072),
			knownRecipes: protocol.NewRecipeCache(256, 6*time.Hour),
			fastClient:   buildRelayClient(prof, cfg.UpstreamSOCKS5),
			bulkClient:   buildRelayClient(prof, cfg.UpstreamSOCKS5),
		}
		app.relays = append(app.relays, rt)
		if prof.Default && app.defaultRelay == nil {
			app.defaultRelay = rt
		}
	}
	if app.defaultRelay == nil && len(app.relays) > 0 {
		app.defaultRelay = app.relays[0]
	}

	directTr := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	if isDirectUpstream(cfg.UpstreamSOCKS5) {
		directTr.DialContext = (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	} else {
		directTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5.Dial(ctx, cfg.UpstreamSOCKS5, addr)
		}
	}
	app.directClient = &http.Client{Transport: directTr}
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

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/stats", a.handleStats)
	adminMux.HandleFunc("/mode", a.handleMode)
	adminMux.HandleFunc("/relay-health", a.handleRelayHealth)
	adminMux.HandleFunc("/", a.handleDashboard)
	adminSrv := &http.Server{Addr: a.cfg.AdminAddr, Handler: adminMux}
	adminLn, err := net.Listen("tcp", a.cfg.AdminAddr)
	if err != nil {
		return fmt.Errorf("admin listen %s: %w", a.cfg.AdminAddr, err)
	}
	defer adminLn.Close()
	go func() {
		if err := adminSrv.Serve(adminLn); err != nil && err != http.ErrServerClosed {
			log.Printf("tokzip-client admin server error: %v", err)
		}
	}()

	ln, err := net.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("proxy listen %s: %w", a.cfg.ListenAddr, err)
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
	log.Printf("tokzip-client %s listening on %s (admin=%s upstream=%s relays=%d activeRelay=%q proxyHost=%q mode=%s minBytes=%d domains=%d)",
		Version, a.cfg.ListenAddr, a.cfg.AdminAddr, upstreamDesc, len(a.relays), selName, a.activeProxyHost(), effMode, a.cfg.BroadbandMinBytes, len(a.allowedDomains.List()))

	go func() {
		<-ctx.Done()
		_ = ln.Close()
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = adminSrv.Shutdown(cctx)
	}()

	var wg sync.WaitGroup
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			continue
		}
		wg.Add(1)
		go func(conn net.Conn) {
			defer wg.Done()
			a.handleConn(conn)
		}(c)
	}
	wg.Wait()
	return nil
}

func (a *ClientApp) handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	st := a.detector.Status()
	effMode, selRelay := a.selectRoute(st)
	proxyHost := a.activeProxyHost()
	activeRelayName := ""
	cbRemaining := int64(0)
	if selRelay != nil {
		activeRelayName = selRelay.profile.Name
		if rem := time.Until(time.Unix(0, selRelay.circuitUntil.Load())); rem > 0 {
			cbRemaining = int64(rem.Seconds())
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

	limit := DefaultStatsRecentLimit
	if limStr := strings.TrimSpace(r.URL.Query().Get("limit")); limStr != "" {
		if strings.EqualFold(limStr, "all") {
			limit = MaxHistoryEntries
		} else if n, err := strconv.Atoi(limStr); err == nil && n > 0 {
			if n > MaxHistoryEntries {
				n = MaxHistoryEntries
			}
			limit = n
		}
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

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version":                 2,
		"version_str":             Version,
		"allowed_domains":         a.allowedDomains.List(),
		"upstream_direct":         isDirectUpstream(a.cfg.UpstreamSOCKS5),
		"started_at":              startedAtStr,
		"uptime_sec":              uptimeSec,
		"mode":                    st,
		"effective_mode":          effMode,
		"active_proxy_host":       proxyHost,
		"active_relay":            activeRelayName,
		"broadband_min_bytes":     a.cfg.BroadbandMinBytes,
		"relay_healthy":           cbRemaining == 0,
		"circuit_open_rem_sec":    cbRemaining,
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
		"passthrough_conns":       a.passthroughCnt.Load(),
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
	})
}

func max0(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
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
	_ = json.NewEncoder(w).Encode(a.detector.Status())
}

func (a *ClientApp) handleConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	targetHost, targetPort, _, err := socks5.AcceptClientProxy(c, br)
	if err != nil {
		return
	}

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

	target := net.JoinHostPort(targetHost, strconv.Itoa(targetPort))
	effMode, relay := a.selectRoute(a.detector.Status())
	relayUp := relay != nil && time.Now().UnixNano() >= relay.circuitUntil.Load()

	if targetPort != 443 || a.ca == nil || !a.allowedDomains.Allows(targetHost) || effMode == netdetect.ModeBypass || !relayUp {
		a.passthroughCnt.Add(1)
		a.passthrough(c, br, peekedPrefix, target)
		return
	}

	leafCert, err := a.ca.CertForDomain(targetHost)
	if err != nil {
		a.passthroughCnt.Add(1)
		a.passthrough(c, br, peekedPrefix, target)
		return
	}

	rc := &prefixConn{Conn: c, r: io.MultiReader(bytes.NewReader(peekedPrefix), br)}
	tlsConn := tls.Server(rc, &tls.Config{
		Certificates: []tls.Certificate{*leafCert},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	if err := tlsConn.Handshake(); err != nil {
		return
	}

	srv := &http.Server{
		ReadHeaderTimeout: 30 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.handleInterceptedHTTP(w, r, targetHost)
		}),
	}
	_ = srv.Serve(&singleConnListener{conn: tlsConn})
}

func (a *ClientApp) handleInterceptedHTTP(w http.ResponseWriter, r *http.Request, targetHost string) {
	t0 := time.Now()
	a.totalReqs.Add(1)

	var wireInBody []byte
	if r.Body != nil {
		var err error
		wireInBody, err = io.ReadAll(io.LimitReader(r.Body, 64*1024*1024))
		_ = r.Body.Close()
		if err != nil {
			http.Error(w, "read request body error", http.StatusBadRequest)
			return
		}
	}

	plainBody := wireInBody
	ce := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if ce == "gzip" && len(wireInBody) > 0 {
		if gr, err := gzip.NewReader(bytes.NewReader(wireInBody)); err == nil {
			if dec, derr := io.ReadAll(gr); derr == nil {
				plainBody = dec
			}
			_ = gr.Close()
		}
	}

	effMode, relay := a.selectRoute(a.detector.Status())
	if effMode == netdetect.ModeBypass || relay == nil || time.Now().UnixNano() < relay.circuitUntil.Load() {
		a.forwardDirect(w, r, targetHost, wireInBody, t0, "direct-bypass", effMode)
		return
	}
	if effMode == netdetect.ModeBroadbandDedup && len(wireInBody) < a.cfg.BroadbandMinBytes {
		a.directSmallReqs.Add(1)
		a.forwardDirect(w, r, targetHost, wireInBody, t0, "direct-small", effMode)
		return
	}

	slimImages := (effMode == netdetect.ModeSatellite) && a.cfg.ImageSlimEnabled
	outURL := *r.URL
	outURL.Scheme = "https"
	outURL.Host = targetHost

	meta := protocol.RelayMeta{
		Method:  r.Method,
		Target:  outURL.String(),
		Headers: protocol.SanitizeRequestHeaders(r.Header),
	}

	prep, err := protocol.PreparePayload(meta, plainBody, slimImages, a.slimCache)
	if err != nil {
		a.forwardDirect(w, r, targetHost, wireInBody, t0, "direct-prep-err", effMode)
		return
	}

	frameBytes, sentHashes, st, err := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{
		Known:        relay.known,
		KnownRecipes: relay.knownRecipes,
	})
	if err != nil {
		a.forwardDirect(w, r, targetHost, wireInBody, t0, "direct-enc-err", effMode)
		return
	}

	lane := "fast"
	client := relay.fastClient
	if len(frameBytes) > FastLaneMaxFrameBytes {
		lane = "bulk"
		client = relay.bulkClient
	}

	resp, totalWireSent, finalStats, err := a.postRelayWithHeal(r.Context(), relay, client, prep, frameBytes, sentHashes, st)
	if err != nil {
		log.Printf("[RELAY-FAIL-OPEN] tokzip-client relay=%s path=%s err=%v (falling back to direct for 30s)", relay.profile.Name, r.URL.Path, err)
		relay.circuitUntil.Store(time.Now().Add(30 * time.Second).UnixNano())
		a.failOpenReqs.Add(1)
		a.forwardDirect(w, r, targetHost, wireInBody, t0, "fail-open", effMode)
		return
	}
	defer resp.Body.Close()

	ttfbMs := max0(time.Since(t0).Milliseconds())
	a.totalTtfbMs.Add(ttfbMs)
	a.ttfbReqs.Add(1)

	a.accelReqs.Add(1)
	a.totalRawBytes.Add(int64(len(wireInBody)))
	a.totalWireBytes.Add(int64(totalWireSent))
	if finalStats.ReusedChunks > 0 {
		a.warmReqs.Add(1)
		a.warmRawBytes.Add(int64(len(wireInBody)))
		a.warmWireBytes.Add(int64(totalWireSent))
	}
	if isInferenceRequest(r.URL.Path, len(wireInBody)) {
		a.infReqs.Add(1)
		a.infRawBytes.Add(int64(len(wireInBody)))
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

	dWire, dRaw := a.streamRelayResponse(w, resp)
	a.downRawBytes.Add(dRaw)
	a.downWireBytes.Add(dWire)

	savedBytes := int(max0(int64(len(wireInBody) - totalWireSent)))
	savedRatio := 0.0
	if len(wireInBody) > 0 {
		savedRatio = float64(len(wireInBody)-totalWireSent) * 100.0 / float64(len(wireInBody))
	}
	downSavedRatio := 0.0
	if dRaw > 0 {
		downSavedRatio = float64(max0(dRaw-dWire)) * 100.0 / float64(dRaw)
	}
	a.recordHistory(ReqSummary{
		Time:           time.Now().Format("15:04:05"),
		Path:           r.URL.Path,
		Mode:           string(effMode),
		RawBytes:       len(wireInBody),
		WireBytes:      totalWireSent,
		SavedBytes:     savedBytes,
		SavedRatio:     savedRatio,
		ReusedChunks:   finalStats.ReusedChunks,
		NewChunks:      finalStats.NewChunks,
		SlimmedImgs:    finalStats.SlimmedImgs,
		RecipeDeltaHit: finalStats.RecipeDeltaHit,
		HeaderDedupHit: finalStats.HeaderDedupHit,
		Lane:           lane,
		Status:         resp.StatusCode,
		TtfbMs:         ttfbMs,
		ElapsedMs:      max0(time.Since(t0).Milliseconds()),
		DownRawBytes:   dRaw,
		DownWireBytes:  dWire,
		DownSavedRatio: downSavedRatio,
		Via:            "relay:" + relay.profile.Name,
	})
}

func (a *ClientApp) postRelayWithHeal(
	ctx context.Context,
	relay *relayRuntime,
	client *http.Client,
	prep *protocol.PreparedPayload,
	frameBytes []byte,
	sentHashes [][32]byte,
	st protocol.EncodedStats,
) (*http.Response, int, protocol.EncodedStats, error) {
	totalWire := len(frameBytes)
	curFrame := frameBytes
	curSent := sentHashes
	curStats := st

	for attempt := 0; attempt < 3; attempt++ {
		resp, err := a.doRelayPost(ctx, relay, client, curFrame)
		if err != nil {
			client.CloseIdleConnections()
			resp, err = a.doRelayPost(ctx, relay, client, curFrame)
			if err != nil {
				return nil, totalWire, curStats, err
			}
		}

		if resp.StatusCode != http.StatusPreconditionRequired || resp.Header.Get("X-TokZip-Missing") != "1" {
			if resp.StatusCode != http.StatusBadGateway && resp.StatusCode < 500 {
				for _, h := range curSent {
					relay.known.Mark(h)
				}
				if len(prep.TextRecipe) >= protocol.MinDeltaPrefix {
					relay.knownRecipes.Put(prep.TextRecipeID, prep.TextRecipe)
				}
			}
			return resp, totalWire, curStats, nil
		}

		var mr protocol.MissingResp
		decErr := json.NewDecoder(resp.Body).Decode(&mr)
		_ = resp.Body.Close()
		if decErr != nil {
			return nil, totalWire, curStats, fmt.Errorf("relay 428 decode err: %w", decErr)
		}

		disableDelta := false
		if mr.BaseMissing {
			relay.knownRecipes.Clear()
			disableDelta = true
		}
		if len(mr.Missing) > 0 {
			relay.known.Forget(mr.Missing)
		}

		nextFrame, nextSent, nextStats, encErr := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{
			Known:         relay.known,
			KnownRecipes:  relay.knownRecipes,
			ForcedMissing: mr.Missing,
			DisableDelta:  disableDelta,
		})
		if encErr != nil {
			return nil, totalWire, curStats, encErr
		}
		totalWire += len(nextFrame)
		curFrame = nextFrame
		curSent = append(curSent, nextSent...)
		curStats = nextStats
	}

	return nil, totalWire, curStats, errors.New("exceeded 428 self-heal retries")
}

func (a *ClientApp) doRelayPost(ctx context.Context, relay *relayRuntime, client *http.Client, frameBytes []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, relay.profile.RelayURL, bytes.NewReader(frameBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Relay-Auth", relay.profile.RelayPSK)
	req.Header.Set("X-Relay-Accept-Encoding", "gzip")
	req.ContentLength = int64(len(frameBytes))
	return client.Do(req)
}

func (a *ClientApp) streamRelayResponse(w http.ResponseWriter, resp *http.Response) (wireRead int64, rawWritten int64) {
	isGzipped := strings.EqualFold(resp.Header.Get("X-Relay-Encoding"), "gzip")
	for k, vv := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Transfer-Encoding") ||
			strings.EqualFold(k, "X-Relay-Encoding") || strings.EqualFold(k, "X-TokZip-Missing") {
			continue
		}
		if isGzipped && strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	cr := &countingReader{r: resp.Body}
	var src io.Reader = cr
	if isGzipped {
		gr, err := gzip.NewReader(cr)
		if err != nil {
			return cr.n, 0
		}
		// Ensure streaming gzip reader returns available bytes immediately per flush rather than filling internal buffer.
		gr.Multistream(false)
		defer gr.Close()
		src = gr
	}

	buf := make([]byte, 8192)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			rawWritten += int64(n)
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	return cr.n, rawWritten
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (a *ClientApp) forwardDirect(w http.ResponseWriter, r *http.Request, targetHost string, body []byte, t0 time.Time, via string, effMode netdetect.Mode) {
	outURL := *r.URL
	outURL.Scheme = "https"
	outURL.Host = targetHost
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), bodyReader)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	for k, vv := range r.Header {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Proxy-Connection") {
			continue
		}
		for _, v := range vv {
			outReq.Header.Add(k, v)
		}
	}
	outReq.ContentLength = int64(len(body))
	resp, err := a.directClient.Do(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ttfbMs := max0(time.Since(t0).Milliseconds())
	a.totalTtfbMs.Add(ttfbMs)
	a.ttfbReqs.Add(1)

	for k, vv := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}
	var downBytes int64
	buf := make([]byte, 8192)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			downBytes += int64(n)
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}

	a.totalRawBytes.Add(int64(len(body)))
	a.totalWireBytes.Add(int64(len(body)))
	a.recordHistory(ReqSummary{
		Time:           time.Now().Format("15:04:05"),
		Path:           r.URL.Path,
		Mode:           string(effMode),
		RawBytes:       len(body),
		WireBytes:      len(body),
		SavedBytes:     0,
		SavedRatio:     0,
		Status:         resp.StatusCode,
		TtfbMs:         ttfbMs,
		ElapsedMs:      max0(time.Since(t0).Milliseconds()),
		DownRawBytes:   downBytes,
		DownWireBytes:  downBytes,
		DownSavedRatio: 0,
		Via:            via,
	})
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
		log.Printf("[ROUTE] tokzip-client active proxy host changed: %q -> %q", old, norm)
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
	a.v2rayLastMod = st.ModTime()
	a.v2rayLastSize = st.Size()
	a.activeProxy = host
	a.v2rayHostMu.Unlock()
	if old != host {
		log.Printf("[ROUTE] tokzip-client active proxy host updated from %s: %q -> %q", path, old, host)
	}
}

func (a *ClientApp) matchRelayByHost(host string) *relayRuntime {
	norm := strings.ToLower(strings.TrimSpace(host))
	if norm == "" {
		return nil
	}
	for _, rt := range a.relays {
		for _, mh := range rt.profile.MatchHosts {
			if strings.EqualFold(strings.TrimSpace(mh), norm) {
				return rt
			}
		}
	}
	return nil
}

func (a *ClientApp) selectRoute(base netdetect.Status) (netdetect.Mode, *relayRuntime) {
	if strings.EqualFold(strings.TrimSpace(base.Override), string(netdetect.ModeBypass)) {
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

	// Auto mode on unrestricted broadband: enable lossless broadband dedup ONLY when co-located relay matches.
	if matched != nil && matched.profile.BroadbandDedup {
		return netdetect.ModeBroadbandDedup, matched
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

func (a *ClientApp) passthrough(c net.Conn, br *bufio.Reader, prefix []byte, target string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	var (
		up  net.Conn
		err error
	)
	if isDirectUpstream(a.cfg.UpstreamSOCKS5) {
		d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		up, err = d.DialContext(ctx, "tcp", target)
	} else {
		up, err = socks5.Dial(ctx, a.cfg.UpstreamSOCKS5, target)
	}
	cancel()
	if err != nil {
		return
	}
	defer up.Close()
	if len(prefix) > 0 {
		if _, err := up.Write(prefix); err != nil {
			return
		}
	}
	if br.Buffered() > 0 {
		rest := make([]byte, br.Buffered())
		if _, err := io.ReadFull(br, rest); err == nil {
			if _, err := up.Write(rest); err != nil {
				return
			}
		}
	}
	errc := make(chan error, 2)
	go func() {
		_, err := io.Copy(up, c)
		errc <- err
	}()
	go func() {
		_, err := io.Copy(c, up)
		errc <- err
	}()
	<-errc
}

type prefixConn struct {
	net.Conn
	r io.Reader
}

func (p *prefixConn) Read(b []byte) (int, error) {
	return p.r.Read(b)
}

type singleConnListener struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() {
		c = l.conn
		l.done = make(chan struct{})
	})
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	if l.done != nil {
		select {
		case <-l.done:
		default:
			close(l.done)
		}
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return l.conn.LocalAddr()
}
