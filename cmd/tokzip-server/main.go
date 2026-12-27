package main

import (
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
	"github.com/wangwingzero/tokzip/internal/protocol"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

var Version = "dev"

const (
	defaultMaxInnerMB            = 128
	defaultResponseHeaderTimeout = 300 * time.Second
	defaultUpstreamConns         = 16
	maxUpstreamConns             = 64
	upstreamHTTP2SendPingTimeout = 20 * time.Second
	upstreamHTTP2PingTimeout     = 10 * time.Second
	serverMaxConcurrentStreams   = 1024
)

func clampUpstreamConns(n int) int {
	if n < 1 {
		return 1
	}
	if n > maxUpstreamConns {
		return maxUpstreamConns
	}
	return n
}

type relayLimits struct {
	maxInnerMB            int
	noDownlinkGzip        bool
	responseHeaderTimeout time.Duration
}

func bindRelayLimits(flags *flag.FlagSet) *relayLimits {
	limits := &relayLimits{}
	flags.IntVar(&limits.maxInnerMB, "max-inner-mb", defaultMaxInnerMB, "Maximum decompressed relay frame size in MiB (1-128)")
	flags.BoolVar(&limits.noDownlinkGzip, "no-downlink-gzip", false, "Disable relay gzip compression on responses")
	flags.DurationVar(&limits.responseHeaderTimeout, "response-header-timeout", defaultResponseHeaderTimeout, "Timeout for upstream response headers after upload")
	return limits
}

func (limits relayLimits) validate() error {
	if limits.maxInnerMB < 1 || limits.maxInnerMB > defaultMaxInnerMB {
		return fmt.Errorf("-max-inner-mb must be within 1..%d", defaultMaxInnerMB)
	}
	if limits.responseHeaderTimeout <= 0 {
		return errors.New("-response-header-timeout must be positive")
	}
	return nil
}

func (server *Server) applyRelayLimits(limits relayLimits) {
	server.maxInnerBytes = int64(limits.maxInnerMB) << 20
	server.noDownlinkGzip = limits.noDownlinkGzip
	applyTransport := func(transport *http.Transport) {
		if transport == nil {
			return
		}
		transport.ResponseHeaderTimeout = limits.responseHeaderTimeout
		transport.DisableCompression = limits.noDownlinkGzip
		if limits.maxInnerMB <= 24 {
			transport.MaxIdleConns = 8
			transport.MaxIdleConnsPerHost = 4
		}
		if limits.maxInnerMB <= 8 {
			transport.MaxIdleConns = 4
			transport.MaxIdleConnsPerHost = 2
			transport.ReadBufferSize = 2048
			transport.WriteBufferSize = 2048
		}
	}
	seen := make(map[*http.Transport]struct{}, len(server.upstreamPool)+1)
	for _, transport := range server.upstreamPool {
		if transport == nil {
			continue
		}
		if _, ok := seen[transport]; ok {
			continue
		}
		seen[transport] = struct{}{}
		applyTransport(transport)
	}
	if server.upstreamTr != nil {
		if _, ok := seen[server.upstreamTr]; !ok {
			applyTransport(server.upstreamTr)
		}
	}
}

type Server struct {
	psk            string
	cache          *protocol.ChunkCache
	recipes        *protocol.RecipeCache
	upstreamTr     *http.Transport
	upstreamPool   []*http.Transport
	upstreamNext   atomic.Uint64
	upstreamBase   string
	allowedDomains *certs.DomainAllowlist
	maxRecipes     int
	maxInnerBytes  int64
	noDownlinkGzip bool
	reconstructSem chan struct{}
	reqCount       atomic.Int64
	rawBytes       atomic.Int64
	wireBytes      atomic.Int64
	downRaw        atomic.Int64
	downWire       atomic.Int64
	missingReqs    atomic.Int64
}

func main() {
	if err := runMain(); err != nil {
		log.Fatal(err)
	}
}

func runMain() error {
	showVersion := flag.Bool("version", false, "Print version and exit")
	listenAddr := flag.String("listen", "0.0.0.0:18443", "TLS listen address")
	certPath := flag.String("cert", "/opt/tokzip/server.crt", "TLS certificate PEM path")
	keyPath := flag.String("key", "/opt/tokzip/server.key", "TLS private key PEM path")
	pskFile := flag.String("psk-file", "/opt/tokzip/psk.key", "PSK file path")
	upstreamProxy := flag.String("upstream-proxy", "", "Optional upstream SOCKS5 proxy host:port (empty = direct)")
	upstreamConns := flag.Int("upstream-conns", defaultUpstreamConns, fmt.Sprintf("Number of upstream HTTP transport shards (1-%d)", maxUpstreamConns))
	cacheMB := flag.Int("cache-mb", 256, "In-memory RAM LRU chunk cache limit in MB")
	cacheTTL := flag.Duration("cache-ttl", 6*time.Hour, "Chunk cache TTL")
	maxRecipes := flag.Int("max-recipes", 256, "In-memory LRU recipe count limit")
	maxReconstruct := flag.Int("max-reconstruct", 0, "Max concurrent decode+upstream-upload slots (0 = unlimited)")
	limits := bindRelayLimits(flag.CommandLine)
	allowedDomainsFlag := flag.String("allowed-domains", strings.Join(certs.DefaultServerAllowedDomains, ","), "Comma-separated allowed upstream AI API domains")
	genCert := flag.Bool("gen-cert", false, "Generate self-signed ECDSA cert/key and print SHA256 fingerprint, then exit")
	hostSAN := flag.String("san", "127.0.0.1", "SAN IP or DNS for -gen-cert")
	flag.Parse()

	if *showVersion {
		fmt.Printf("tokzip-server %s\n", Version)
		return nil
	}

	if *genCert {
		fp, err := ensureSelfSignedCert(*certPath, *keyPath, *hostSAN)
		if err != nil {
			return fmt.Errorf("gen-cert failed: %w", err)
		}
		fmt.Printf("CERT_SHA256=%s\n", fp)
		return nil
	}

	if err := limits.validate(); err != nil {
		return err
	}
	pskBytes, err := os.ReadFile(*pskFile)
	if err != nil {
		return fmt.Errorf("read psk-file failed: %w", err)
	}
	psk := strings.TrimSpace(string(pskBytes))
	if len(psk) < 32 {
		return fmt.Errorf("psk too short")
	}

	if _, err := os.Stat(*certPath); os.IsNotExist(err) {
		if _, err := ensureSelfSignedCert(*certPath, *keyPath, *hostSAN); err != nil {
			return fmt.Errorf("auto-gen cert failed: %w", err)
		}
	}
	cert, err := tls.LoadX509KeyPair(*certPath, *keyPath)
	if err != nil {
		return fmt.Errorf("load TLS cert/key failed: %w", err)
	}
	fp := certFingerprint(&cert)

	allowlist := certs.NewDomainAllowlist(strings.Split(*allowedDomainsFlag, ","))
	resolvedUpstreamConns := clampUpstreamConns(*upstreamConns)
	pool := make([]*http.Transport, 0, resolvedUpstreamConns)
	for range resolvedUpstreamConns {
		pool = append(pool, newUpstreamTransport(*upstreamProxy))
	}
	srv := NewRelayServerWithOptions(psk, int64(*cacheMB)*1024*1024, *cacheTTL, *maxRecipes, *maxReconstruct, pool[0], "", allowlist)
	srv.setUpstreamPool(pool)
	srv.applyRelayLimits(*limits)

	ln, httpSrv, err := srv.ListenAndPrepare(*listenAddr, cert)
	if err != nil {
		return err
	}
	log.Printf("tokzip-server %s listening on %s (cache=%dMB ttl=%s maxRecipes=%d maxReconstruct=%d upstreamConns=%d upstreamProxy=%t domains=%d fp=%s)",
		Version, *listenAddr, *cacheMB, *cacheTTL, srv.maxRecipes, *maxReconstruct, len(srv.upstreamPool), *upstreamProxy != "", len(allowlist.List()), fp)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveAndDrain(ctx, httpSrv, ln, 5*time.Second)
}

func serveAndDrain(ctx context.Context, server *http.Server, listener net.Listener, grace time.Duration) error {
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(listener) }()
	var serveErr error
	select {
	case serveErr = <-finished:
	case <-ctx.Done():
		drainCtx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := server.Shutdown(drainCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		serveErr = <-finished
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return fmt.Errorf("serve error: %w", serveErr)
	}
	return nil
}

func NewRelayServer(psk string, cacheBytes int64, cacheTTL time.Duration, tr *http.Transport, upstreamBase string) *Server {
	return NewRelayServerWithLimits(psk, cacheBytes, cacheTTL, 256, 0, tr, upstreamBase)
}

func NewRelayServerWithLimits(psk string, cacheBytes int64, cacheTTL time.Duration, maxRecipes int, maxReconstruct int, tr *http.Transport, upstreamBase string) *Server {
	return NewRelayServerWithOptions(psk, cacheBytes, cacheTTL, maxRecipes, maxReconstruct, tr, upstreamBase, certs.NewDomainAllowlist(certs.DefaultServerAllowedDomains))
}

func NewRelayServerWithOptions(psk string, cacheBytes int64, cacheTTL time.Duration, maxRecipes int, maxReconstruct int, tr *http.Transport, upstreamBase string, allowlist *certs.DomainAllowlist) *Server {
	if maxRecipes <= 0 {
		maxRecipes = 256
	}
	if allowlist == nil {
		allowlist = certs.NewDomainAllowlist(certs.DefaultServerAllowedDomains)
	}
	var sem chan struct{}
	if maxReconstruct > 0 {
		sem = make(chan struct{}, maxReconstruct)
	}
	var pool []*http.Transport
	if tr != nil {
		pool = []*http.Transport{tr}
	}
	return &Server{
		psk:            psk,
		cache:          protocol.NewChunkCache(cacheBytes, cacheTTL),
		recipes:        protocol.NewRecipeCache(maxRecipes, cacheTTL),
		upstreamTr:     tr,
		upstreamPool:   pool,
		upstreamBase:   upstreamBase,
		allowedDomains: allowlist,
		maxRecipes:     maxRecipes,
		maxInnerBytes:  defaultMaxInnerMB << 20,
		reconstructSem: sem,
	}
}

func (s *Server) setUpstreamPool(pool []*http.Transport) {
	cleaned := make([]*http.Transport, 0, len(pool))
	for _, tr := range pool {
		if tr != nil {
			cleaned = append(cleaned, tr)
		}
	}
	s.upstreamPool = cleaned
	if len(cleaned) > 0 {
		s.upstreamTr = cleaned[0]
	} else {
		s.upstreamTr = nil
	}
}

func (s *Server) nextUpstreamTransport() *http.Transport {
	if n := len(s.upstreamPool); n > 0 {
		idx := (s.upstreamNext.Add(1) - 1) % uint64(n)
		return s.upstreamPool[idx]
	}
	return s.upstreamTr
}

func (s *Server) ListenAndPrepare(listenAddr string, cert tls.Certificate) (net.Listener, *http.Server, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/v1/relay", s.handleRelay)

	httpSrv := &http.Server{
		Addr:    listenAddr,
		Handler: mux,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS13,
			NextProtos:   []string{"h2", "http/1.1"},
		},
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams: serverMaxConcurrentStreams,
		},
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       180 * time.Second,
	}

	ln, err := tls.Listen("tcp", listenAddr, httpSrv.TLSConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("tls listen %s failed: %w", listenAddr, err)
	}
	return ln, httpSrv, nil
}

func newUpstreamTransport(upstreamSOCKS string) *http.Transport {
	tr := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ResponseHeaderTimeout: defaultResponseHeaderTimeout,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: upstreamHTTP2SendPingTimeout,
			PingTimeout:     upstreamHTTP2PingTimeout,
		},
	}
	if upstreamSOCKS != "" {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5.Dial(ctx, upstreamSOCKS, addr)
		}
	} else {
		tr.DialContext = (&net.Dialer{
			Timeout:   20 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	}
	return tr
}

func (s *Server) checkAuth(r *http.Request) bool {
	got := r.Header.Get("X-Relay-Auth")
	if len(got) != len(s.psk) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.psk)) == 1
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuth(r) {
		http.NotFound(w, r)
		return
	}
	cnt, bytesUsed := s.cache.Stats()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                   true,
		"version":              2,
		"version_str":          Version,
		"allowed_domains":      s.allowedDomains.List(),
		"reqs":                 s.reqCount.Load(),
		"raw_bytes":            s.rawBytes.Load(),
		"wire_bytes":           s.wireBytes.Load(),
		"down_raw_bytes":       s.downRaw.Load(),
		"down_wire_bytes":      s.downWire.Load(),
		"missing_reqs":         s.missingReqs.Load(),
		"cache_chunks":         cnt,
		"cache_bytes":          bytesUsed,
		"cache_capacity_bytes": s.cache.Capacity(),
		"max_inner_bytes":      s.maxInnerBytes,
		"downlink_gzip":        !s.noDownlinkGzip,
		"recipes_cached":       s.recipes.Len(),
		"upstream_conns":       len(s.upstreamPool),
	})
}

func (server *Server) decodeRelayFrame(request *http.Request) (protocol.RelayMeta, *protocol.ReconstructedBody, protocol.MissingResp, int64, error) {
	if request.ContentLength > protocol.MaxWireBytes {
		return protocol.RelayMeta{}, nil, protocol.MissingResp{}, 0, protocol.ErrFrameTooLarge
	}
	wire := &io.LimitedReader{R: request.Body, N: protocol.MaxWireBytes + 1}
	meta, body, missing, size, err := protocol.DecodeStreamV2Limited(wire, server.cache, server.recipes, server.maxInnerBytes)
	if !errors.Is(err, protocol.ErrFrameTooLarge) {
		if _, drainErr := io.Copy(io.Discard, wire); err == nil {
			err = drainErr
		}
	}
	if wire.N == 0 {
		return protocol.RelayMeta{}, nil, protocol.MissingResp{}, protocol.MaxWireBytes + 1, protocol.ErrFrameTooLarge
	}
	return meta, body, missing, size, err
}

func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuth(r) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	t0 := time.Now()
	// Acquire concurrency slot BEFORE reading/decompressing r.Body so concurrent
	// uploads backpressure over HTTP/2 flow control instead of piling up in Go heap.
	if s.reconstructSem != nil {
		select {
		case s.reconstructSem <- struct{}{}:
		case <-r.Context().Done():
			return
		}
	}
	var releaseOnce sync.Once
	releaseSem := func() {
		if s.reconstructSem == nil {
			return
		}
		releaseOnce.Do(func() {
			<-s.reconstructSem
		})
	}
	defer releaseSem()

	meta, body, mr, wireLen, err := s.decodeRelayFrame(r)
	if errors.Is(err, protocol.ErrFrameTooLarge) {
		releaseSem()
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		w.Header().Set("X-TokZip-Bypass", "1")
		if frameID := r.Header.Get("X-TokZip-Frame"); frameID != "" && len(frameID) <= 128 {
			w.Header().Set("X-TokZip-Frame", frameID)
		}
		http.Error(w, "relay frame exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}
	_ = r.Body.Close()
	if err != nil {
		log.Printf("[RELAY-BAD-FRAME] wire=%d err=%v", wireLen, err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if mr.BaseMissing || len(mr.Missing) > 0 {
		s.missingReqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-TokZip-Missing", "1")
		w.WriteHeader(http.StatusPreconditionRequired)
		_ = json.NewEncoder(w).Encode(mr)
		log.Printf("[RELAY-428] baseMissing=%v missingChunks=%d wire=%d", mr.BaseMissing, len(mr.Missing), wireLen)
		return
	}

	targetURL, err := validateRelayTarget(meta.Target, s.allowedDomains, s.upstreamBase)
	if err != nil {
		http.Error(w, "target forbidden", http.StatusForbidden)
		return
	}

	rawLen := body.TotalLen
	s.reqCount.Add(1)
	s.rawBytes.Add(rawLen)
	s.wireBytes.Add(wireLen)

	var uploadBody *uploadReleaseReader
	var reqBody io.Reader
	if rawLen > 0 {
		uploadBody = &uploadReleaseReader{
			rc:      body.NewReader(),
			release: releaseSem,
		}
		reqBody = uploadBody
	}
	// Release handler stack reference to ReconstructedBody before RoundTrip so
	// its segment slice can be reclaimed as soon as upload finishes (before TTFB).
	body = nil

	finishUpload := releaseSem
	if uploadBody != nil {
		ub := uploadBody
		finishUpload = func() {
			_ = ub.Close()
		}
	}
	outCtx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				finishUpload()
			}
		},
	})
	outReq, err := http.NewRequestWithContext(outCtx, meta.Method, targetURL, reqBody)
	if err != nil {
		finishUpload()
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	for k, vv := range meta.Headers {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "connection" || lk == "proxy-connection" ||
			lk == "content-length" || lk == "content-encoding" || lk == "transfer-encoding" ||
			lk == "x-relay-auth" || lk == "x-tokzip-frame" {
			continue
		}
		for _, v := range vv {
			outReq.Header.Add(k, v)
		}
	}
	outReq.ContentLength = rawLen

	upTr := s.nextUpstreamTransport()
	if upTr == nil {
		finishUpload()
		log.Printf("[UPSTREAM-ERR] target=%s wire=%d raw=%d err=nil-upstream-transport elapsed=%s",
			safeTargetPath(targetURL), wireLen, rawLen, time.Since(t0).Round(time.Millisecond))
		w.Header().Set("X-TokZip-Relay-Error", "upstream-failed")
		http.Error(w, "upstream request failed; outcome unknown", http.StatusBadGateway)
		return
	}
	resp, err := upTr.RoundTrip(outReq)
	// Guarantee upload reader cleanup and slot release if RoundTrip exited
	// before upload completed (e.g. dial/TLS error, early abort, custom transport).
	finishUpload()
	uploadBody = nil
	reqBody = nil
	outReq = nil
	if err != nil {
		log.Printf("[UPSTREAM-ERR] target=%s wire=%d raw=%d err=%T(%s) elapsed=%s",
			safeTargetPath(targetURL), wireLen, rawLen, err, sanitizeUpstreamErr(err), time.Since(t0).Round(time.Millisecond))
		w.Header().Set("X-TokZip-Relay-Error", "upstream-failed")
		http.Error(w, "upstream request failed; outcome unknown", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Transfer-Encoding") ||
			strings.EqualFold(k, "X-TokZip-Missing") || strings.EqualFold(k, "X-TokZip-Bypass") ||
			strings.EqualFold(k, "X-TokZip-Frame") || strings.EqualFold(k, "X-TokZip-Relay-Error") ||
			strings.EqualFold(k, "X-Relay-Encoding") {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}

	hasBody := meta.Method != http.MethodHead && resp.StatusCode >= 200 && resp.StatusCode != http.StatusNoContent &&
		resp.StatusCode != http.StatusResetContent && resp.StatusCode != http.StatusNotModified
	useGzipDown := hasBody && !s.noDownlinkGzip && strings.Contains(strings.ToLower(r.Header.Get("X-Relay-Accept-Encoding")), "gzip") &&
		resp.Header.Get("Content-Encoding") == "" &&
		isCompressibleCT(resp.Header.Get("Content-Type"))

	if useGzipDown || !hasBody {
		w.Header().Del("Content-Length")
	}
	if useGzipDown {
		w.Header().Set("X-Relay-Encoding", "gzip")
	}
	w.WriteHeader(resp.StatusCode)
	var respRaw, respWire int64
	if hasBody {
		respRaw, respWire, err = s.writeRelayStream(w, resp.Body, useGzipDown)
	}
	s.downRaw.Add(respRaw)
	s.downWire.Add(respWire)
	if err != nil {
		log.Printf("[RELAY-INTERRUPTED] path=%s status=%d respRaw=%d respWire=%d err=%v", safeTargetPath(targetURL), resp.StatusCode, respRaw, respWire, err)
		panic(http.ErrAbortHandler)
	}
	log.Printf("[RELAY-OK] path=%s wire=%d raw=%d status=%d respRaw=%d respWire=%d elapsed=%s",
		safeTargetPath(targetURL), wireLen, rawLen, resp.StatusCode, respRaw, respWire, time.Since(t0).Round(time.Millisecond))
}

func (server *Server) writeRelayStream(writer http.ResponseWriter, source io.Reader, compress bool) (int64, int64, error) {
	controller := http.NewResponseController(writer)
	flush := func() error {
		err := controller.Flush()
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	counter := &countingWriter{w: writer}
	var output io.Writer = counter
	var compressor *gzip.Writer
	if compress {
		var err error
		compressor, err = gzip.NewWriterLevel(counter, gzip.BestSpeed)
		if err != nil {
			return 0, 0, err
		}
		if err := compressor.Flush(); err != nil {
			return 0, counter.n, err
		}
		output = compressor
	}
	if err := flush(); err != nil {
		return 0, counter.n, err
	}
	bufferSize := 8192
	if server.maxInnerBytes <= 24<<20 {
		bufferSize = 4096
	}
	buffer := make([]byte, bufferSize)
	var rawBytes int64
	for {
		count, readErr := source.Read(buffer)
		if count > 0 {
			rawBytes += int64(count)
			written, err := output.Write(buffer[:count])
			if err != nil {
				return rawBytes, counter.n, err
			}
			if written != count {
				return rawBytes, counter.n, io.ErrShortWrite
			}
			if compressor != nil {
				if err := compressor.Flush(); err != nil {
					return rawBytes, counter.n, err
				}
			}
			if err := flush(); err != nil {
				return rawBytes, counter.n, err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return rawBytes, counter.n, readErr
		}
	}
	if compressor != nil {
		if err := compressor.Close(); err != nil {
			return rawBytes, counter.n, err
		}
		if err := flush(); err != nil {
			return rawBytes, counter.n, err
		}
	}
	return rawBytes, counter.n, nil
}

type uploadReleaseReader struct {
	rc      io.ReadCloser
	release func()
	once    sync.Once
}

func (r *uploadReleaseReader) finish() error {
	var closeErr error
	r.once.Do(func() {
		if r.rc != nil {
			closeErr = r.rc.Close()
		}
		if r.release != nil {
			r.release()
		}
	})
	return closeErr
}

func (r *uploadReleaseReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if err == io.EOF {
		_ = r.finish()
	}
	return n, err
}

func (r *uploadReleaseReader) Close() error {
	return r.finish()
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func isCompressibleCT(ct string) bool {
	low := strings.ToLower(ct)
	return strings.Contains(low, "text/") || strings.Contains(low, "application/json") || strings.Contains(low, "javascript") || strings.Contains(low, "xml")
}

func validateRelayTarget(raw string, allow *certs.DomainAllowlist, testOverride string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if allow == nil || !allow.Allows(u.Hostname()) {
		return "", fmt.Errorf("host %q not allowed", u.Hostname())
	}
	if testOverride != "" {
		ov, err := url.Parse(testOverride)
		if err != nil {
			return "", err
		}
		u.Scheme = ov.Scheme
		u.Host = ov.Host
		return u.String(), nil
	}
	u.Scheme = "https"
	return u.String(), nil
}

func safeTargetPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid>"
	}
	return u.Hostname() + u.Path
}

var urlQueryFragRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>?#]+)[?#][^\s"'<>]*`)

func sanitizeUpstreamErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	var stripURLs func(error)
	stripURLs = func(cur error) {
		if cur == nil {
			return
		}
		if ue, ok := cur.(*url.Error); ok && ue.URL != "" && strings.ContainsAny(ue.URL, "?#") {
			clean := safeTargetPath(ue.URL)
			s = strings.ReplaceAll(s, strconv.Quote(ue.URL), strconv.Quote(clean))
			s = strings.ReplaceAll(s, ue.URL, clean)
		}
		if multi, ok := cur.(interface{ Unwrap() []error }); ok {
			for _, sub := range multi.Unwrap() {
				stripURLs(sub)
			}
			return
		}
		stripURLs(errors.Unwrap(cur))
	}
	stripURLs(err)
	return urlQueryFragRe.ReplaceAllString(s, "$1")
}

func ensureSelfSignedCert(certPath, keyPath, san string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		return "", err
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", err
	}
	now := time.Now().Add(-1 * time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "tokzip-server"},
		NotBefore:    now,
		NotAfter:     now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, s := range strings.Split(san, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if ip := net.ParseIP(s); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, s)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return "", err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return "", err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func certFingerprint(c *tls.Certificate) string {
	if len(c.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(sum[:])
}
