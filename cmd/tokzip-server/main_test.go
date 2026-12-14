package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
	"github.com/wangwingzero/tokzip/internal/protocol"
)

func TestReconstructSemReleasedBeforeSSECompletion(t *testing.T) {
	var pskRaw [32]byte
	if _, err := rand.Read(pskRaw[:]); err != nil {
		t.Fatal(err)
	}
	psk := hex.EncodeToString(pskRaw[:])

	releaseSSE := make(chan struct{})
	var reqCount atomic.Int64

	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// Keep the first two SSE streams open until releaseSSE closes.
		if n <= 2 {
			_, _ = io.WriteString(w, "data: {\"chunk\":1}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-releaseSSE:
			case <-r.Context().Done():
			}
		}
		_, _ = io.WriteString(w, "data: {\"done\":true}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer upstreamSrv.Close()

	upTr := upstreamSrv.Client().Transport.(*http.Transport).Clone()
	srv := NewRelayServerWithLimits(psk, 16*1024*1024, time.Hour, 128, 2, upTr, upstreamSrv.URL)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", srv.handleHealthz)
	mux.HandleFunc("/v1/relay", srv.handleRelay)
	relaySrv := httptest.NewServer(mux)
	defer relaySrv.Close()

	client := relaySrv.Client()
	known := protocol.NewKnownSet(1024)
	knownRecipes := protocol.NewRecipeCache(64, time.Hour)

	postRelay := func(payload string) (*http.Response, error) {
		meta := protocol.RelayMeta{
			Method: http.MethodPost,
			Target: "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse",
			Headers: map[string][]string{
				"Content-Type": {"application/json"},
			},
		}
		prep, err := protocol.PreparePayload(meta, []byte(payload), false, nil)
		if err != nil {
			return nil, err
		}
		frame, _, _, err := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{
			Known:        known,
			KnownRecipes: knownRecipes,
		})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Relay-Auth", psk)
		req.Header.Set("X-Relay-Accept-Encoding", "gzip")
		return client.Do(req)
	}

	// Start 2 SSE streams that pause mid-stream after sending headers.
	resp1, err := postRelay(`{"req":1}`)
	if err != nil {
		t.Fatalf("req1 failed: %v", err)
	}
	defer resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("req1 status=%d", resp1.StatusCode)
	}

	resp2, err := postRelay(`{"req":2}`)
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("req2 status=%d", resp2.StatusCode)
	}

	// While stream 1 and stream 2 are still open, a 3rd concurrent request must still
	// acquire the semaphore, hit RoundTrip, and get HTTP 200 without blocking on SSE finish.
	done3 := make(chan error, 1)
	go func() {
		resp3, err := postRelay(`{"req":3}`)
		if err != nil {
			done3 <- err
			return
		}
		defer resp3.Body.Close()
		_, _ = io.ReadAll(resp3.Body)
		if resp3.StatusCode != http.StatusOK {
			done3 <- http.ErrHandlerTimeout
			return
		}
		done3 <- nil
	}()

	select {
	case err := <-done3:
		if err != nil {
			close(releaseSSE)
			t.Fatalf("req3 failed while first 2 SSE streams held open: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(releaseSSE)
		t.Fatal("req3 timed out waiting for reconstructSem while SSE streams were open")
	}

	close(releaseSSE)
	_, _ = io.ReadAll(resp1.Body)
	_, _ = io.ReadAll(resp2.Body)
}

func TestCustomAllowedDomainsAndForbiddenTarget(t *testing.T) {
	psk := "test_relay_psk_0123456789abcdef0123456789abcdef"

	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstreamSrv.Close()

	allow := certs.NewDomainAllowlist([]string{"api.openai.com", "custom.llm.example"})
	upTr := upstreamSrv.Client().Transport.(*http.Transport).Clone()
	srv := NewRelayServerWithOptions(psk, 8*1024*1024, time.Hour, 64, 4, upTr, upstreamSrv.URL, allow)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", srv.handleHealthz)
	mux.HandleFunc("/v1/relay", srv.handleRelay)
	relaySrv := httptest.NewServer(mux)
	defer relaySrv.Close()

	postTarget := func(target string) int {
		meta := protocol.RelayMeta{
			Method:  http.MethodPost,
			Target:  target,
			Headers: map[string][]string{"Content-Type": {"application/json"}},
		}
		prep, err := protocol.PreparePayload(meta, []byte(`{"model":"gpt"}`), false, nil)
		if err != nil {
			t.Fatal(err)
		}
		frame, _, _, err := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
		req.Header.Set("X-Relay-Auth", psk)
		resp, err := relaySrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode
	}

	if code := postTarget("https://api.openai.com/v1/chat/completions"); code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for api.openai.com, got %d", code)
	}
	if code := postTarget("https://evil.example.com/v1/steal"); code != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 for evil.example.com, got %d", code)
	}

	// Verify /healthz rejects bad PSK with 404 and reports allowed_domains on valid PSK
	badReq, _ := http.NewRequest(http.MethodGet, relaySrv.URL+"/healthz", nil)
	badResp, err := relaySrv.Client().Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unauthorized /healthz, got %d", badResp.StatusCode)
	}

	okReq, _ := http.NewRequest(http.MethodGet, relaySrv.URL+"/healthz", nil)
	okReq.Header.Set("X-Relay-Auth", psk)
	okResp, err := relaySrv.Client().Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	defer okResp.Body.Close()
	var hz struct {
		OK             bool     `json:"ok"`
		AllowedDomains []string `json:"allowed_domains"`
	}
	if err := json.NewDecoder(okResp.Body).Decode(&hz); err != nil {
		t.Fatal(err)
	}
	if !hz.OK || len(hz.AllowedDomains) != 2 {
		t.Fatalf("unexpected /healthz response: %+v", hz)
	}
}

func TestMissingHeaderMarkerAndUpstreamHeaderStripping(t *testing.T) {
	var pskRaw [32]byte
	if _, err := rand.Read(pskRaw[:]); err != nil {
		t.Fatal(err)
	}
	psk := hex.EncodeToString(pskRaw[:])

	var upstreamHits atomic.Int64
	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-TokZip-Missing", "1")
		w.Header().Set("X-Relay-Encoding", "gzip")
		w.Header().Set("X-Upstream-Kept", "yes")
		if r.URL.Path == "/v1/upstream-428" {
			w.WriteHeader(http.StatusPreconditionRequired)
			_, _ = io.WriteString(w, "origin-428")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "raw-bytes")
	}))
	defer upstreamSrv.Close()

	upTr := upstreamSrv.Client().Transport.(*http.Transport).Clone()
	srv := NewRelayServerWithLimits(psk, 8*1024*1024, time.Hour, 64, 4, upTr, upstreamSrv.URL)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", srv.handleRelay)
	relaySrv := httptest.NewServer(mux)
	defer relaySrv.Close()

	// (a) Missing chunk triggers pre-upstream HTTP 428 with explicit X-TokZip-Missing: 1 marker.
	meta := protocol.RelayMeta{
		Method:  http.MethodPost,
		Target:  "https://api.openai.com/v1/chat/completions",
		Headers: map[string][]string{"Content-Type": {"application/json"}},
	}
	prep, err := protocol.PreparePayload(meta, []byte(`{"messages":[{"role":"user","content":"hello world"}]}`), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	known := protocol.NewKnownSet(64)
	for h := range prep.AllChunks {
		known.Mark(h)
	}
	missingFrame, _, _, err := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{Known: known})
	if err != nil {
		t.Fatal(err)
	}
	req428, _ := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(missingFrame))
	req428.Header.Set("X-Relay-Auth", psk)
	resp428, err := relaySrv.Client().Do(req428)
	if err != nil {
		t.Fatal(err)
	}
	defer resp428.Body.Close()
	if resp428.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("expected HTTP 428 on missing chunks, got %d", resp428.StatusCode)
	}
	if got := resp428.Header.Get("X-TokZip-Missing"); got != "1" {
		t.Fatalf("expected X-TokZip-Missing=1 on server 428, got %q", got)
	}
	var mr protocol.MissingResp
	if err := json.NewDecoder(resp428.Body).Decode(&mr); err != nil {
		t.Fatalf("decode 428 body: %v", err)
	}
	if len(mr.Missing) == 0 {
		t.Fatalf("expected non-empty missing hashes in 428 response")
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream should not be called on pre-upstream 428, got %d hits", upstreamHits.Load())
	}

	// (b) Upstream-injected X-TokZip-Missing and X-Relay-Encoding must be stripped on non-gzipped responses (both 200 and origin 428).
	for _, tc := range []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{path: "/v1/ok", wantStatus: http.StatusOK, wantBody: "raw-bytes"},
		{path: "/v1/upstream-428", wantStatus: http.StatusPreconditionRequired, wantBody: "origin-428"},
	} {
		m := protocol.RelayMeta{
			Method:  http.MethodPost,
			Target:  "https://api.openai.com" + tc.path,
			Headers: map[string][]string{"Content-Type": {"application/json"}},
		}
		p, err := protocol.PreparePayload(m, []byte(`{"path":"`+tc.path+`"}`), false, nil)
		if err != nil {
			t.Fatal(err)
		}
		frame, _, _, err := protocol.EncodeFrameV2(p, protocol.EncodeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
		req.Header.Set("X-Relay-Auth", psk)
		req.Header.Set("X-Relay-Accept-Encoding", "gzip") // non-compressible application/octet-stream -> useGzipDown=false
		resp, err := relaySrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != tc.wantStatus {
			t.Fatalf("%s: status=%d want=%d", tc.path, resp.StatusCode, tc.wantStatus)
		}
		if string(body) != tc.wantBody {
			t.Fatalf("%s: body=%q want=%q", tc.path, string(body), tc.wantBody)
		}
		if got := resp.Header.Get("X-TokZip-Missing"); got != "" {
			t.Fatalf("%s: upstream X-TokZip-Missing leaked: %q", tc.path, got)
		}
		if got := resp.Header.Get("X-Relay-Encoding"); got != "" {
			t.Fatalf("%s: upstream X-Relay-Encoding leaked: %q", tc.path, got)
		}
		if got := resp.Header.Get("X-Upstream-Kept"); got != "yes" {
			t.Fatalf("%s: ordinary upstream header missing: %q", tc.path, got)
		}
	}
}

func TestStreamingRelayLargePayloadLowMemory(t *testing.T) {
	var pskRaw [32]byte
	if _, err := rand.Read(pskRaw[:]); err != nil {
		t.Fatal(err)
	}
	psk := hex.EncodeToString(pskRaw[:])

	// Build a ~11MB realistic payload containing repeated context text + inline binary images.
	imgRaw := make([]byte, 180*1024)
	if _, err := rand.Read(imgRaw); err != nil {
		t.Fatal(err)
	}
	imgB64 := base64.StdEncoding.EncodeToString(imgRaw)
	baseText := strings.Repeat("TokZip streaming relay low-memory verification context segment.\n", 170000)
	payload := []byte(fmt.Sprintf(
		`{"model":"gemini-test","request":{"contents":[{"role":"user","parts":[{"text":%q},{"inlineData":{"mimeType":"image/png","data":%q}},{"inlineData":{"mimeType":"image/png","data":%q}},{"text":"turn-end"}]}]}}`,
		baseText, imgB64, imgB64,
	))
	expectedSum := sha256.Sum256(payload)
	if len(payload) < 10*1024*1024 {
		t.Fatalf("expected >10MB payload, got %d", len(payload))
	}

	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		n, err := io.Copy(h, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if n != int64(len(payload)) || hex.EncodeToString(h.Sum(nil)) != hex.EncodeToString(expectedSum[:]) {
			http.Error(w, fmt.Sprintf("body mismatch len=%d want=%d", n, len(payload)), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"ok\":true}\n\n")
	}))
	defer upstreamSrv.Close()

	upTr := upstreamSrv.Client().Transport.(*http.Transport).Clone()
	srv := NewRelayServerWithLimits(psk, 32*1024*1024, time.Hour, 64, 2, upTr, upstreamSrv.URL)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay", srv.handleRelay)
	relaySrv := httptest.NewServer(mux)
	defer relaySrv.Close()

	client := relaySrv.Client()
	known := protocol.NewKnownSet(65536)
	knownRecipes := protocol.NewRecipeCache(64, time.Hour)

	meta := protocol.RelayMeta{
		Method:  http.MethodPost,
		Target:  "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse",
		Headers: map[string][]string{"Content-Type": {"application/json"}},
	}
	prep, err := protocol.PreparePayload(meta, payload, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Warm turn 1
	frame1, sent1, _, err := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{Known: known, KnownRecipes: knownRecipes})
	if err != nil {
		t.Fatal(err)
	}
	req1, _ := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame1))
	req1.Header.Set("X-Relay-Auth", psk)
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("warm turn1 status=%d", resp1.StatusCode)
	}
	for _, h := range sent1 {
		known.Mark(h)
	}
	knownRecipes.Put(prep.TextRecipeID, prep.TextRecipe)

	// Prepare warm delta frame and fire 6 concurrently.
	frame2, _, _, err := protocol.EncodeFrameV2(prep, protocol.EncodeOptions{Known: known, KnownRecipes: knownRecipes})
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame2))
			req.Header.Set("X-Relay-Auth", psk)
			resp, err := client.Do(req)
			if err != nil {
				errs <- err
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("status=%d body=%s", resp.StatusCode, string(body))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent warm turn failed: %v", err)
	}

	runtime.ReadMemStats(&after)
	allocMB := float64(after.TotalAlloc-before.TotalAlloc) / (1024 * 1024)
	t.Logf("6x concurrent %.1fMB warm requests (wire=%dB each): totalAllocDelta=%.2fMB heapInuse=%.2fMB",
		float64(len(payload))/1048576, len(frame2), allocMB, float64(after.HeapInuse)/1048576)
	if allocMB > 40 {
		t.Fatalf("unexpectedly high allocation delta for 6x 11MB streaming relay: %.2fMB", allocMB)
	}
}
