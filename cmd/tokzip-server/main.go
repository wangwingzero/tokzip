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
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
	"github.com/wangwingzero/tokzip/internal/protocol"
	"github.com/wangwingzero/tokzip/internal/socks5"
)

var Version = "dev"

type Server struct {
	psk            string
	cache          *protocol.ChunkCache
	recipes        *protocol.RecipeCache
	upstreamTr     *http.Transport
	upstreamBase   string
	allowedDomains *certs.DomainAllowlist
	maxRecipes     int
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
	cacheMB := flag.Int("cache-mb", 256, "In-memory RAM LRU chunk cache limit in MB")
	cacheTTL := flag.Duration("cache-ttl", 6*time.Hour, "Chunk cache TTL")
	maxRecipes := flag.Int("max-recipes", 256, "In-memory LRU recipe count limit")
	maxReconstruct := flag.Int("max-reconstruct", 0, "Max concurrent decode+upstream-upload slots (0 = unlimited)")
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
	tr := newUpstreamTransport(*upstreamProxy)
	srv := NewRelayServerWithOptions(psk, int64(*cacheMB)*1024*1024, *cacheTTL, *maxRecipes, *maxReconstruct, tr, "", allowlist)

	ln, httpSrv, err := srv.ListenAndPrepare(*listenAddr, cert)
	if err != nil {
		return err
	}
	log.Printf("tokzip-server %s listening on %s (cache=%dMB ttl=%s maxRecipes=%d maxReconstruct=%d upstream=%q domains=%d fp=%s)",
		Version, *listenAddr, *cacheMB, *cacheTTL, srv.maxRecipes, *maxReconstruct, *upstreamProxy, len(allowlist.List()), fp)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(cctx)
	}()

	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("serve error: %w", err)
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
	return &Server{
		psk:            psk,
		cache:          protocol.NewChunkCache(cacheBytes, cacheTTL),
		recipes:        protocol.NewRecipeCache(maxRecipes, cacheTTL),
		upstreamTr:     tr,
		upstreamBase:   upstreamBase,
		allowedDomains: allowlist,
		maxRecipes:     maxRecipes,
		reconstructSem: sem,
	}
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
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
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
		"ok":              true,
		"version":         2,
		"version_str":     Version,
		"allowed_domains": s.allowedDomains.List(),
		"reqs":            s.reqCount.Load(),
		"raw_bytes":       s.rawBytes.Load(),
		"wire_bytes":      s.wireBytes.Load(),
		"down_raw_bytes":  s.downRaw.Load(),
		"down_wire_bytes": s.downWire.Load(),
		"missing_reqs":    s.missingReqs.Load(),
		"cache_chunks":    cnt,
		"cache_bytes":     bytesUsed,
		"recipes_cached":  s.recipes.Len(),
	})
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
	semReleased := false
	releaseSem := func() {
		if s.reconstructSem != nil && !semReleased {
			semReleased = true
			<-s.reconstructSem
		}
	}
	defer releaseSem()

	meta, body, mr, wireLen, err := protocol.DecodeStreamV2(io.LimitReader(r.Body, 64*1024*1024), s.cache, s.recipes)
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

	var reqBody io.Reader
	if rawLen > 0 {
		reqBody = body.NewReader()
	}
	outReq, err := http.NewRequestWithContext(r.Context(), meta.Method, targetURL, reqBody)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if rawLen > 0 {
		rb := body
		outReq.GetBody = func() (io.ReadCloser, error) {
			return rb.NewReader(), nil
		}
	}
	for k, vv := range meta.Headers {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "connection" || lk == "proxy-connection" ||
			lk == "content-length" || lk == "content-encoding" || lk == "transfer-encoding" ||
			lk == "x-relay-auth" {
			continue
		}
		for _, v := range vv {
			outReq.Header.Add(k, v)
		}
	}
	outReq.ContentLength = rawLen

	resp, err := s.upstreamTr.RoundTrip(outReq)
	// Release streaming body plan and concurrency slot before SSE streaming starts.
	body = nil
	reqBody = nil
	outReq = nil
	releaseSem()
	if err != nil {
		log.Printf("[UPSTREAM-ERR] target=%s wire=%d raw=%d err=%v elapsed=%s",
			safeTargetPath(targetURL), wireLen, rawLen, err, time.Since(t0).Round(time.Millisecond))
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Transfer-Encoding") ||
			strings.EqualFold(k, "X-TokZip-Missing") || strings.EqualFold(k, "X-Relay-Encoding") {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}

	useGzipDown := strings.Contains(strings.ToLower(r.Header.Get("X-Relay-Accept-Encoding")), "gzip") &&
		resp.Header.Get("Content-Encoding") == "" &&
		isCompressibleCT(resp.Header.Get("Content-Type"))

	if useGzipDown {
		w.Header().Del("Content-Length")
		w.Header().Set("X-Relay-Encoding", "gzip")
	}
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	var respRaw int64
	cw := &countingWriter{w: w}
	var gz *gzip.Writer
	var dst io.Writer = cw
	if useGzipDown {
		gz, _ = gzip.NewWriterLevel(cw, gzip.BestSpeed)
		dst = gz
	}

	buf := make([]byte, 8192)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			respRaw += int64(n)
			if _, werr := dst.Write(buf[:n]); werr != nil {
				break
			}
			if gz != nil {
				_ = gz.Flush()
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
	if gz != nil {
		_ = gz.Close()
		if canFlush {
			flusher.Flush()
		}
	}

	s.downRaw.Add(respRaw)
	s.downWire.Add(cw.n)
	log.Printf("[RELAY-OK] path=%s wire=%d raw=%d status=%d respRaw=%d respWire=%d elapsed=%s",
		safeTargetPath(targetURL), wireLen, rawLen, resp.StatusCode, respRaw, cw.n, time.Since(t0).Round(time.Millisecond))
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
