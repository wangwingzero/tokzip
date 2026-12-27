package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/protocol"
)

func testRandomPSK(t *testing.T) string {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw[:])
}

func encodeTestFrame(t *testing.T, method, target string, payload []byte, opts protocol.EncodeOptions) []byte {
	t.Helper()
	meta := protocol.RelayMeta{
		Method: method,
		Target: target,
		Headers: map[string][]string{
			"Content-Type": {"application/json"},
		},
	}
	prep, err := protocol.PreparePayload(meta, payload, false, nil)
	if err != nil {
		t.Fatalf("PreparePayload: %v", err)
	}
	frame, _, _, err := protocol.EncodeFrameV2(prep, opts)
	if err != nil {
		t.Fatalf("EncodeFrameV2: %v", err)
	}
	return frame
}

func startUpstreamServer(t *testing.T, enableHTTP2 bool, handler http.HandlerFunc) (*httptest.Server, *http.Transport) {
	t.Helper()
	up := httptest.NewUnstartedServer(handler)
	up.EnableHTTP2 = enableHTTP2
	up.StartTLS()
	t.Cleanup(up.Close)

	tr := up.Client().Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = enableHTTP2
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 32
	t.Cleanup(tr.CloseIdleConnections)
	return up, tr
}

func TestReconstructSemReleasedBeforeUpstreamTTFB(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enableHTTP2 bool
	}{
		{name: "http1", enableHTTP2: false},
		{name: "http2", enableHTTP2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				maxReconstruct = 2
				numRequests    = 8
				ttfbDelay      = 250 * time.Millisecond
			)
			psk := testRandomPSK(t)
			payload := []byte(`{"model":"test-model","prompt":"` + strings.Repeat("tokzip-ttfb-concurrency-", 256) + `"}`)

			var inFlight atomic.Int64
			var peakInFlight atomic.Int64
			var protoMismatch atomic.Int64
			var bodyMismatch atomic.Int64

			upstreamSrv, upTr := startUpstreamServer(t, tc.enableHTTP2, func(w http.ResponseWriter, r *http.Request) {
				if tc.enableHTTP2 && r.ProtoMajor != 2 {
					protoMismatch.Add(1)
				}
				got, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(got, payload) {
					bodyMismatch.Add(1)
					http.Error(w, "body mismatch", http.StatusBadRequest)
					return
				}

				cur := inFlight.Add(1)
				for {
					prev := peakInFlight.Load()
					if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)

				select {
				case <-time.After(ttfbDelay):
				case <-r.Context().Done():
					return
				}

				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"ok\":true}\n\n")
			})

			srv := NewRelayServerWithLimits(psk, 16<<20, time.Hour, 64, maxReconstruct, upTr, upstreamSrv.URL)
			relaySrv := httptest.NewServer(http.HandlerFunc(srv.handleRelay))
			defer relaySrv.Close()

			client := relaySrv.Client()
			client.Transport.(*http.Transport).MaxIdleConnsPerHost = numRequests * 2
			client.Timeout = 10 * time.Second

			frame := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/chat/completions", payload, protocol.EncodeOptions{})

			start := make(chan struct{})
			errs := make(chan error, numRequests)
			var wg sync.WaitGroup
			for i := 0; i < numRequests; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					req, err := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
					if err != nil {
						errs <- err
						return
					}
					req.Header.Set("X-Relay-Auth", psk)
					resp, err := client.Do(req)
					if err != nil {
						errs <- fmt.Errorf("req %d: %w", idx, err)
						return
					}
					body, readErr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if readErr != nil {
						errs <- fmt.Errorf("req %d read: %w", idx, readErr)
						return
					}
					if resp.StatusCode != http.StatusOK || string(body) != "data: {\"ok\":true}\n\n" {
						errs <- fmt.Errorf("req %d: status=%d body=%q", idx, resp.StatusCode, string(body))
					}
				}(i)
			}

			t0 := time.Now()
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)
			close(errs)

			for err := range errs {
				t.Fatalf("concurrent request failed: %v", err)
			}
			if protoMismatch.Load() != 0 {
				t.Fatalf("expected HTTP/2 upstream requests, got %d non-HTTP/2 requests", protoMismatch.Load())
			}
			if bodyMismatch.Load() != 0 {
				t.Fatalf("upstream observed %d body mismatches", bodyMismatch.Load())
			}
			peak := peakInFlight.Load()
			t.Logf("%s: %d concurrent requests with maxReconstruct=%d, ttfb=%s -> elapsed=%s peakInFlight=%d",
				tc.name, numRequests, maxReconstruct, ttfbDelay, elapsed.Round(time.Millisecond), peak)

			// If reconstructSem were held until RoundTrip returned, 8 requests with
			// maxReconstruct=2 would serialize into 4 waves (~4*ttfb = 1000ms) with peak=2.
			if peak < 6 {
				t.Fatalf("expected high upstream concurrency (>= 6 simultaneous in-flight), got peak=%d (reconstructSem likely held during TTFB)", peak)
			}
			if elapsed >= 3*ttfbDelay {
				t.Fatalf("expected ~1x TTFB wall time (< %s), got %s (requests appear serialized)", 3*ttfbDelay, elapsed)
			}
			if used := len(srv.reconstructSem); used != 0 {
				t.Fatalf("reconstructSem leaked %d slot(s)", used)
			}
		})
	}
}

func TestReconstructSemEmptyBodyReleasedBeforeTTFB(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enableHTTP2 bool
	}{
		{name: "http1", enableHTTP2: false},
		{name: "http2", enableHTTP2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				maxReconstruct = 2
				numRequests    = 8
				ttfbDelay      = 250 * time.Millisecond
			)
			psk := testRandomPSK(t)

			var inFlight atomic.Int64
			var peakInFlight atomic.Int64

			upstreamSrv, upTr := startUpstreamServer(t, tc.enableHTTP2, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				cur := inFlight.Add(1)
				for {
					prev := peakInFlight.Load()
					if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)

				select {
				case <-time.After(ttfbDelay):
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"empty":true}`)
			})

			srv := NewRelayServerWithLimits(psk, 8<<20, time.Hour, 32, maxReconstruct, upTr, upstreamSrv.URL)
			relaySrv := httptest.NewServer(http.HandlerFunc(srv.handleRelay))
			defer relaySrv.Close()

			client := relaySrv.Client()
			client.Transport.(*http.Transport).MaxIdleConnsPerHost = numRequests * 2
			client.Timeout = 10 * time.Second

			frame := encodeTestFrame(t, http.MethodGet, "https://api.openai.com/v1/models", nil, protocol.EncodeOptions{})

			start := make(chan struct{})
			errs := make(chan error, numRequests)
			var wg sync.WaitGroup
			for i := 0; i < numRequests; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					req, err := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
					if err != nil {
						errs <- err
						return
					}
					req.Header.Set("X-Relay-Auth", psk)
					resp, err := client.Do(req)
					if err != nil {
						errs <- fmt.Errorf("req %d: %w", idx, err)
						return
					}
					body, readErr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != `{"empty":true}` {
						errs <- fmt.Errorf("req %d: status=%d body=%q err=%v", idx, resp.StatusCode, string(body), readErr)
					}
				}(i)
			}

			t0 := time.Now()
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)
			close(errs)

			for err := range errs {
				t.Fatalf("empty-body concurrent request failed: %v", err)
			}
			peak := peakInFlight.Load()
			t.Logf("%s empty-body: %d concurrent requests with maxReconstruct=%d -> elapsed=%s peakInFlight=%d",
				tc.name, numRequests, maxReconstruct, elapsed.Round(time.Millisecond), peak)

			if peak < 6 {
				t.Fatalf("expected high upstream concurrency (>= 6) for empty-body requests, got peak=%d", peak)
			}
			if elapsed >= 3*ttfbDelay {
				t.Fatalf("expected ~1x TTFB wall time (< %s) for empty-body requests, got %s", 3*ttfbDelay, elapsed)
			}
			if used := len(srv.reconstructSem); used != 0 {
				t.Fatalf("reconstructSem leaked %d slot(s)", used)
			}
		})
	}
}

func TestReconstructSemNoLeakOrDoubleReleaseAcrossPaths(t *testing.T) {
	psk := testRandomPSK(t)

	bodyReceived := make(chan struct{}, 1)
	upstreamSrv, upTr := startUpstreamServer(t, true, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/hang-ttfb":
			select {
			case bodyReceived <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		case "/v1/abort":
			panic(http.ErrAbortHandler)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	})

	// maxReconstruct = 1 makes any leak block the very next request and any
	// double-release deadlock immediately on <-s.reconstructSem.
	srv := NewRelayServerWithLimits(psk, 8<<20, time.Hour, 32, 1, upTr, upstreamSrv.URL)
	srv.applyRelayLimits(relayLimits{maxInnerMB: 1, responseHeaderTimeout: 2 * time.Second})

	relaySrv := httptest.NewServer(http.HandlerFunc(srv.handleRelay))
	defer relaySrv.Close()
	client := relaySrv.Client()
	client.Timeout = 5 * time.Second

	assertSemEmpty := func(label string) {
		t.Helper()
		if used := len(srv.reconstructSem); used != 0 {
			t.Fatalf("%s: expected 0 slots in reconstructSem, got %d", label, used)
		}
	}

	doFrame := func(ctx context.Context, frame []byte, contentLength int64) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
		if err != nil {
			return nil, err
		}
		if contentLength > 0 {
			req.ContentLength = contentLength
		}
		req.Header.Set("X-Relay-Auth", psk)
		return client.Do(req)
	}

	// 1. Empty body -> 200
	emptyFrame := encodeTestFrame(t, http.MethodGet, "https://api.openai.com/v1/ok", nil, protocol.EncodeOptions{})
	resp, err := doFrame(context.Background(), emptyFrame, 0)
	if err != nil {
		t.Fatalf("empty body: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty body: status=%d", resp.StatusCode)
	}
	assertSemEmpty("empty-body")

	// 2. 428 missing chunks
	meta428 := protocol.RelayMeta{Method: http.MethodPost, Target: "https://api.openai.com/v1/ok"}
	prep428, err := protocol.PreparePayload(meta428, []byte(`{"msg":"missing-chunks-check"}`), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	known := protocol.NewKnownSet(32)
	for h := range prep428.AllChunks {
		known.Mark(h)
	}
	frame428, _, _, err := protocol.EncodeFrameV2(prep428, protocol.EncodeOptions{Known: known})
	if err != nil {
		t.Fatal(err)
	}
	resp, err = doFrame(context.Background(), frame428, 0)
	if err != nil {
		t.Fatalf("428 request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("428 request: status=%d", resp.StatusCode)
	}
	assertSemEmpty("428-missing")

	// 3. 413 oversize (inner limit > 1 MiB)
	bigPayload := make([]byte, (1<<20)+128*1024)
	if _, err := rand.Read(bigPayload); err != nil {
		t.Fatal(err)
	}
	frame413 := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/ok", bigPayload, protocol.EncodeOptions{})
	resp, err = doFrame(context.Background(), frame413, 0)
	if err != nil {
		t.Fatalf("413 request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || resp.Header.Get("X-TokZip-Bypass") != "1" {
		t.Fatalf("413 request: status=%d bypass=%q", resp.StatusCode, resp.Header.Get("X-TokZip-Bypass"))
	}
	assertSemEmpty("413-oversize")

	// 4. 400 decode error (corrupt frame)
	resp, err = doFrame(context.Background(), []byte("NOT_AGYW_BAD_FRAME"), 0)
	if err != nil {
		t.Fatalf("400 bad frame: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("400 bad frame: status=%d", resp.StatusCode)
	}
	assertSemEmpty("400-decode-err")

	// 5. 403 forbidden target
	frame403 := encodeTestFrame(t, http.MethodPost, "https://evil.invalid/v1/ok", []byte(`{}`), protocol.EncodeOptions{})
	resp, err = doFrame(context.Background(), frame403, 0)
	if err != nil {
		t.Fatalf("403 forbidden: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("403 forbidden: status=%d", resp.StatusCode)
	}
	assertSemEmpty("403-forbidden")

	// 6. Upstream error (502 abort / reset)
	frameAbort := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/abort", []byte(`{"abort":true}`), protocol.EncodeOptions{})
	resp, err = doFrame(context.Background(), frameAbort, 0)
	if err != nil {
		t.Fatalf("502 upstream abort: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("502 upstream abort: status=%d", resp.StatusCode)
	}
	assertSemEmpty("502-upstream-abort")

	// 7. Upstream dial failure (502) on an unreachable transport
	failTr := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial refused")
		},
	}
	failSrv := NewRelayServerWithLimits(psk, 4<<20, time.Hour, 16, 1, failTr, "https://127.0.0.1:1")
	failRec := httptest.NewRecorder()
	okFrame := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/ok", []byte(`{"dial":"fail"}`), protocol.EncodeOptions{})
	failReq := httptest.NewRequest(http.MethodPost, "/v1/relay", bytes.NewReader(okFrame))
	failReq.Header.Set("X-Relay-Auth", psk)
	failSrv.handleRelay(failRec, failReq)
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("502 dial error: status=%d", failRec.Code)
	}
	if used := len(failSrv.reconstructSem); used != 0 {
		t.Fatalf("502 dial error: leaked %d slot(s)", used)
	}

	// 8a. Context cancellation AFTER upload finished (during upstream TTFB wait)
	ctxTTFB, cancelTTFB := context.WithCancel(context.Background())
	frameHang := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/hang-ttfb", []byte(`{"cancel":"ttfb"}`), protocol.EncodeOptions{})
	hangDone := make(chan error, 1)
	go func() {
		r, err := doFrame(ctxTTFB, frameHang, 0)
		if r != nil {
			_ = r.Body.Close()
		}
		hangDone <- err
	}()
	select {
	case <-bodyReceived:
	case <-time.After(3 * time.Second):
		cancelTTFB()
		t.Fatal("upstream never received hang-ttfb body")
	}
	// Even BEFORE canceling ctxTTFB, the slot must already be free so another
	// request succeeds while hang-ttfb is stuck waiting for headers.
	okResp, err := doFrame(context.Background(), okFrame, 0)
	if err != nil {
		cancelTTFB()
		t.Fatalf("concurrent request while hang-ttfb waited for headers failed: %v", err)
	}
	_, _ = io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		cancelTTFB()
		t.Fatalf("concurrent request while hang-ttfb waited: status=%d", okResp.StatusCode)
	}
	cancelTTFB()
	<-hangDone
	// Wait briefly for server handler goroutine to unwind and ensure no double-release or leak.
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.reconstructSem) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	assertSemEmpty("cancel-during-ttfb")

	// 8b. Context cancellation WHILE blocked acquiring reconstructSem
	srv.reconstructSem <- struct{}{}
	cancelCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	recCanceled := httptest.NewRecorder()
	reqCanceled := httptest.NewRequest(http.MethodPost, "/v1/relay", bytes.NewReader(okFrame)).WithContext(cancelCtx)
	reqCanceled.Header.Set("X-Relay-Auth", psk)
	srv.handleRelay(recCanceled, reqCanceled)
	if len(srv.reconstructSem) != 1 {
		t.Fatalf("cancel while waiting for sem altered held slot count: got %d, want 1", len(srv.reconstructSem))
	}
	<-srv.reconstructSem
	assertSemEmpty("cancel-waiting-for-sem")

	// 8c. Context cancellation MID-UPLOAD (before body reaches EOF)
	midUploadStarted := make(chan struct{})
	midUploadTr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(midUploadStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	midSrv := NewRelayServerWithLimits(psk, 4<<20, time.Hour, 16, 1, midUploadTr, "https://127.0.0.1:1")
	midCtx, cancelMid := context.WithCancel(context.Background())
	midDone := make(chan struct{})
	go func() {
		defer close(midDone)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/relay", bytes.NewReader(okFrame)).WithContext(midCtx)
		req.Header.Set("X-Relay-Auth", psk)
		midSrv.handleRelay(rec, req)
	}()
	select {
	case <-midUploadStarted:
	case <-time.After(2 * time.Second):
		cancelMid()
		t.Fatal("mid-upload dial did not start")
	}
	cancelMid()
	select {
	case <-midDone:
	case <-time.After(2 * time.Second):
		t.Fatal("mid-upload handler did not exit after cancel")
	}
	if used := len(midSrv.reconstructSem); used != 0 {
		t.Fatalf("cancel-mid-upload: leaked %d slot(s)", used)
	}

	// 9. Final healthy request confirms semaphore is completely healthy and unblocked.
	finalResp, err := doFrame(context.Background(), okFrame, 0)
	if err != nil {
		t.Fatalf("final healthy request failed: %v", err)
	}
	_, _ = io.ReadAll(finalResp.Body)
	_ = finalResp.Body.Close()
	if finalResp.StatusCode != http.StatusOK {
		t.Fatalf("final healthy request: status=%d", finalResp.StatusCode)
	}
	assertSemEmpty("final-ok")
}

type spyReadCloser struct {
	r          io.Reader
	closeCount atomic.Int64
	closeErr   error
}

func (s *spyReadCloser) Read(p []byte) (int, error) {
	return s.r.Read(p)
}

func (s *spyReadCloser) Close() error {
	s.closeCount.Add(1)
	return s.closeErr
}

func TestUploadReleaseReaderUnitAndConcurrency(t *testing.T) {
	t.Run("eof-releases-before-close", func(t *testing.T) {
		spy := &spyReadCloser{r: strings.NewReader("hello-tokzip")}
		var released atomic.Int64
		ur := &uploadReleaseReader{
			rc:      spy,
			release: func() { released.Add(1) },
		}
		got, err := io.ReadAll(ur)
		if err != nil || string(got) != "hello-tokzip" {
			t.Fatalf("ReadAll = %q, err = %v", string(got), err)
		}
		if spy.closeCount.Load() != 1 || released.Load() != 1 {
			t.Fatalf("after EOF expected close=1 release=1, got close=%d release=%d", spy.closeCount.Load(), released.Load())
		}
		if err := ur.Close(); err != nil {
			t.Fatalf("second Close err = %v", err)
		}
		if spy.closeCount.Load() != 1 || released.Load() != 1 {
			t.Fatalf("after Close expected close=1 release=1, got close=%d release=%d", spy.closeCount.Load(), released.Load())
		}
	})

	t.Run("early-close-releases-once", func(t *testing.T) {
		wantErr := errors.New("close boom")
		spy := &spyReadCloser{r: strings.NewReader("abcdef"), closeErr: wantErr}
		var released atomic.Int64
		ur := &uploadReleaseReader{
			rc:      spy,
			release: func() { released.Add(1) },
		}
		buf := make([]byte, 2)
		if n, err := ur.Read(buf); err != nil || n != 2 {
			t.Fatalf("partial Read = %d, %v", n, err)
		}
		if spy.closeCount.Load() != 0 || released.Load() != 0 {
			t.Fatalf("partial Read should not release yet: close=%d release=%d", spy.closeCount.Load(), released.Load())
		}
		if err := ur.Close(); !errors.Is(err, wantErr) {
			t.Fatalf("Close err = %v, want %v", err, wantErr)
		}
		if spy.closeCount.Load() != 1 || released.Load() != 1 {
			t.Fatalf("after early Close expected close=1 release=1, got close=%d release=%d", spy.closeCount.Load(), released.Load())
		}
	})

	t.Run("concurrent-read-and-close-with-reconstructed-body", func(t *testing.T) {
		body, missing := protocol.BuildReconstructedBody([][]byte{[]byte(strings.Repeat("payload-segment-", 1024))}, nil)
		if len(missing) != 0 {
			t.Fatalf("unexpected missing: %v", missing)
		}
		var released atomic.Int64
		ur := &uploadReleaseReader{
			rc:      body.NewReader(),
			release: func() { released.Add(1) },
		}
		body = nil

		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _ = io.Copy(io.Discard, ur)
			}()
		}
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = ur.Close()
			}()
		}
		close(start)
		wg.Wait()

		if released.Load() != 1 {
			t.Fatalf("expected release called exactly once, got %d", released.Load())
		}
		if n, err := ur.Read(make([]byte, 16)); n != 0 || err != io.EOF {
			t.Fatalf("post-close Read = (%d, %v), want (0, io.EOF)", n, err)
		}
	})
}

func TestReconstructSemMixedConcurrencyStress(t *testing.T) {
	psk := testRandomPSK(t)

	upstreamSrv, upTr := startUpstreamServer(t, true, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-time.After(60 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	srv := NewRelayServerWithLimits(psk, 16<<20, time.Hour, 64, 2, upTr, upstreamSrv.URL)
	relaySrv := httptest.NewServer(http.HandlerFunc(srv.handleRelay))
	defer relaySrv.Close()
	client := relaySrv.Client()
	client.Transport.(*http.Transport).MaxIdleConnsPerHost = 32
	client.Timeout = 10 * time.Second

	postFrame := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/chat/completions", []byte(`{"stress":true}`), protocol.EncodeOptions{})
	emptyFrame := encodeTestFrame(t, http.MethodGet, "https://api.openai.com/v1/models", nil, protocol.EncodeOptions{})

	meta428 := protocol.RelayMeta{Method: http.MethodPost, Target: "https://api.openai.com/v1/chat/completions"}
	prep428, err := protocol.PreparePayload(meta428, []byte(`{"missing":"stress-chunk"}`), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	known := protocol.NewKnownSet(32)
	for h := range prep428.AllChunks {
		known.Mark(h)
	}
	frame428, _, _, err := protocol.EncodeFrameV2(prep428, protocol.EncodeOptions{Known: known})
	if err != nil {
		t.Fatal(err)
	}

	const total = 24
	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			var cancel context.CancelFunc
			var frame []byte
			var wantStatus int

			switch idx % 5 {
			case 0, 1:
				frame = postFrame
				wantStatus = http.StatusOK
			case 2:
				frame = emptyFrame
				wantStatus = http.StatusOK
			case 3:
				frame = frame428
				wantStatus = http.StatusPreconditionRequired
			case 4:
				ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()
				frame = postFrame
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
			if err != nil {
				errs <- err
				return
			}
			req.Header.Set("X-Relay-Auth", psk)
			resp, err := client.Do(req)
			if idx%5 == 4 {
				if resp != nil {
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
				return
			}
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", idx, err)
				return
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != wantStatus {
				errs <- fmt.Errorf("worker %d: status=%d want=%d", idx, resp.StatusCode, wantStatus)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("mixed stress worker failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for len(srv.reconstructSem) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if used := len(srv.reconstructSem); used != 0 {
		t.Fatalf("reconstructSem leaked %d slot(s) after mixed stress", used)
	}
}

func TestUpstreamTransportPoolRoundRobinAndLimits(t *testing.T) {
	// Verify clampUpstreamConns bounds.
	for _, tc := range []struct {
		in   int
		want int
	}{
		{-5, 1},
		{0, 1},
		{1, 1},
		{defaultUpstreamConns, defaultUpstreamConns},
		{maxUpstreamConns, maxUpstreamConns},
		{maxUpstreamConns + 100, maxUpstreamConns},
	} {
		if got := clampUpstreamConns(tc.in); got != tc.want {
			t.Fatalf("clampUpstreamConns(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}

	// Verify ListenAndPrepare sets HTTP2.MaxConcurrentStreams.
	certDir := t.TempDir()
	certPath := filepath.Join(certDir, "server.crt")
	keyPath := filepath.Join(certDir, "server.key")
	if _, err := ensureSelfSignedCert(certPath, keyPath, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		remoteAddrs = make(map[string]int)
		inFlight    atomic.Int64
		maxInFlight atomic.Int64
		h2Count     atomic.Int64
	)
	upstreamSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if r.ProtoMajor == 2 {
			h2Count.Add(1)
		}
		mu.Lock()
		remoteAddrs[r.RemoteAddr]++
		mu.Unlock()
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	upstreamSrv.EnableHTTP2 = true
	upstreamSrv.Config.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: serverMaxConcurrentStreams}
	upstreamSrv.StartTLS()
	defer upstreamSrv.Close()

	const shardCount = 4
	baseTr := upstreamSrv.Client().Transport.(*http.Transport)
	pool := make([]*http.Transport, 0, shardCount)
	for range shardCount {
		tr := baseTr.Clone()
		tr.ForceAttemptHTTP2 = true
		tr.MaxIdleConns = 128
		tr.MaxIdleConnsPerHost = 64
		tr.HTTP2 = &http.HTTP2Config{
			SendPingTimeout: upstreamHTTP2SendPingTimeout,
			PingTimeout:     upstreamHTTP2PingTimeout,
		}
		t.Cleanup(tr.CloseIdleConnections)
		pool = append(pool, tr)
	}

	// Verify newUpstreamTransport defaults.
	defaultTr := newUpstreamTransport("")
	t.Cleanup(defaultTr.CloseIdleConnections)
	if defaultTr.MaxIdleConns != 128 || defaultTr.MaxIdleConnsPerHost != 64 || defaultTr.ResponseHeaderTimeout != 300*time.Second {
		t.Fatalf("unexpected default transport tuning: idle=%d idlePerHost=%d hdrTimeout=%s",
			defaultTr.MaxIdleConns, defaultTr.MaxIdleConnsPerHost, defaultTr.ResponseHeaderTimeout)
	}
	if defaultTr.HTTP2 == nil || defaultTr.HTTP2.SendPingTimeout != upstreamHTTP2SendPingTimeout || defaultTr.HTTP2.PingTimeout != upstreamHTTP2PingTimeout {
		t.Fatalf("unexpected default transport HTTP2 config: %+v", defaultTr.HTTP2)
	}

	srv := NewRelayServerWithLimits(t.Name(), 16<<20, time.Hour, 128, 32, pool[0], upstreamSrv.URL)
	ln, httpSrv, err := srv.ListenAndPrepare("127.0.0.1:0", cert)
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	if httpSrv.HTTP2 == nil || httpSrv.HTTP2.MaxConcurrentStreams != serverMaxConcurrentStreams {
		t.Fatalf("unexpected server HTTP2 config: %+v", httpSrv.HTTP2)
	}

	// Verify empty pool safety on setUpstreamPool and applyRelayLimits.
	srv.setUpstreamPool(nil)
	if len(srv.upstreamPool) != 0 || srv.upstreamTr != nil || srv.nextUpstreamTransport() != nil {
		t.Fatalf("empty pool did not clear upstream transport cleanly")
	}
	srv.applyRelayLimits(relayLimits{maxInnerMB: 8, noDownlinkGzip: true, responseHeaderTimeout: 5 * time.Second})

	// Install the 4-shard pool and verify applyRelayLimits hits every shard.
	srv.setUpstreamPool(pool)
	if len(srv.upstreamPool) != shardCount || srv.upstreamTr != pool[0] {
		t.Fatalf("unexpected pool state: len=%d firstMatch=%t", len(srv.upstreamPool), srv.upstreamTr == pool[0])
	}
	srv.applyRelayLimits(relayLimits{maxInnerMB: 8, noDownlinkGzip: true, responseHeaderTimeout: 11 * time.Second})
	for i, tr := range pool {
		if tr.ResponseHeaderTimeout != 11*time.Second || !tr.DisableCompression ||
			tr.MaxIdleConns != 4 || tr.MaxIdleConnsPerHost != 2 ||
			tr.ReadBufferSize != 2048 || tr.WriteBufferSize != 2048 {
			t.Fatalf("shard %d missing micro relay limits: hdr=%s disableGzip=%t idle=%d/%d buf=%d/%d",
				i, tr.ResponseHeaderTimeout, tr.DisableCompression,
				tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.ReadBufferSize, tr.WriteBufferSize)
		}
	}
	// Restore normal limits for the 220-request concurrency test.
	for _, tr := range pool {
		tr.MaxIdleConns = 128
		tr.MaxIdleConnsPerHost = 64
		tr.ReadBufferSize = 0
		tr.WriteBufferSize = 0
	}
	srv.applyRelayLimits(relayLimits{maxInnerMB: defaultMaxInnerMB, noDownlinkGzip: false, responseHeaderTimeout: defaultResponseHeaderTimeout})
	for i, tr := range pool {
		if tr.ResponseHeaderTimeout != 300*time.Second || tr.DisableCompression {
			t.Fatalf("shard %d missing restored limits: hdr=%s disableGzip=%t",
				i, tr.ResponseHeaderTimeout, tr.DisableCompression)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", srv.handleHealthz)
	mux.HandleFunc("/v1/relay", srv.handleRelay)
	relaySrv := httptest.NewUnstartedServer(mux)
	relaySrv.EnableHTTP2 = true
	relaySrv.Config.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: serverMaxConcurrentStreams}
	relaySrv.StartTLS()
	defer relaySrv.Close()

	// Verify /healthz reports upstream_conns.
	hzReq, _ := http.NewRequest(http.MethodGet, relaySrv.URL+"/healthz", nil)
	hzReq.Header.Set("X-Relay-Auth", t.Name())
	hzResp, err := relaySrv.Client().Do(hzReq)
	if err != nil {
		t.Fatal(err)
	}
	var hz map[string]any
	if err := json.NewDecoder(hzResp.Body).Decode(&hz); err != nil {
		hzResp.Body.Close()
		t.Fatal(err)
	}
	hzResp.Body.Close()
	if hz["upstream_conns"] != float64(shardCount) {
		t.Fatalf("/healthz upstream_conns = %v, want %d", hz["upstream_conns"], shardCount)
	}

	frame := encodeTestFrame(t, http.MethodPost, "https://api.openai.com/v1/chat/completions", []byte(`{"msg":"pool-concurrency"}`), protocol.EncodeOptions{})

	clientTr := relaySrv.Client().Transport.(*http.Transport).Clone()
	clientTr.ForceAttemptHTTP2 = true
	clientTr.MaxIdleConns = 64
	clientTr.MaxIdleConnsPerHost = 64
	t.Cleanup(clientTr.CloseIdleConnections)
	client := &http.Client{Transport: clientTr, Timeout: 20 * time.Second}

	// Warm up one HTTP/2 connection so the 220-request burst exercises
	// MaxConcurrentStreams=1024 multiplexing rather than cold-dialing 220
	// parallel TCP SYNs into Windows loopback's listen backlog.
	warmReq, _ := http.NewRequest(http.MethodGet, relaySrv.URL+"/healthz", nil)
	warmReq.Header.Set("X-Relay-Auth", t.Name())
	warmResp, err := client.Do(warmReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, warmResp.Body)
	warmResp.Body.Close()

	const totalReqs = 220
	var wg sync.WaitGroup
	errCh := make(chan error, totalReqs)
	for i := range totalReqs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, relaySrv.URL+"/v1/relay", bytes.NewReader(frame))
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("X-Relay-Auth", t.Name())
			resp, err := client.Do(req)
			if err != nil {
				errCh <- fmt.Errorf("req %d: %w", idx, err)
				return
			}
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				errCh <- fmt.Errorf("req %d read: %w", idx, readErr)
				return
			}
			if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
				errCh <- fmt.Errorf("req %d status=%d body=%q", idx, resp.StatusCode, string(body))
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if got := len(srv.reconstructSem); got != 0 {
		t.Fatalf("leaked reconstructSem slots: %d", got)
	}
	if got := h2Count.Load(); got != totalReqs {
		t.Fatalf("expected all %d upstream requests over HTTP/2, got %d", totalReqs, got)
	}
	mu.Lock()
	distinctConns := len(remoteAddrs)
	counts := make(map[string]int, len(remoteAddrs))
	for k, v := range remoteAddrs {
		counts[k] = v
	}
	mu.Unlock()
	if distinctConns < shardCount {
		t.Fatalf("expected requests distributed across >= %d distinct TCP connections, got %d (%v)", shardCount, distinctConns, counts)
	}
	t.Logf("220 concurrent H2 requests succeeded: distinctUpstreamConns=%d maxInFlight=%d counts=%v",
		distinctConns, maxInFlight.Load(), counts)
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestServerRelayErrorHeaderOnUpstreamFailureAndStripping(t *testing.T) {
	if got := sanitizeUpstreamErr(nil); got != "" {
		t.Fatalf("sanitizeUpstreamErr(nil) = %q, want empty", got)
	}

	// (a) Upstream failure emits X-TokZip-Relay-Error: upstream-failed and logs
	// sanitized concrete error messages without leaking URL query secrets.
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cases := []struct {
		name      string
		err       error
		wantLog   string
		forbidLog []string
	}{
		{
			name: "url-error-with-nested-url-secret",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.openai.com/v1/chat?key=SUPER_SECRET_TOKEN&alt=sse#frag",
				Err: errors.New("dial failed: https://proxy.internal/api?token=INNER_SECRET_999"),
			},
			wantLog:   "dial failed",
			forbidLog: []string{"SUPER_SECRET_TOKEN", "INNER_SECRET_999", "alt=sse", "#frag"},
		},
		{
			name: "wrapped-relative-url-error",
			err: fmt.Errorf("wrap: %w", &url.Error{
				Op:  "Post",
				URL: "/v1/stream?auth=REL_SECRET_777",
				Err: io.EOF,
			}),
			wantLog:   "EOF",
			forbidLog: []string{"REL_SECRET_777"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			tr := newUpstreamTransport("")
			tr.RegisterProtocol("https", failingRoundTripper{err: tc.err})
			t.Cleanup(tr.CloseIdleConnections)

			srv := NewRelayServerWithLimits(t.Name(), 8<<20, time.Hour, 16, 1, tr, "")
			req := relayRequest(t, http.MethodPost, []byte(`{"x":1}`), false)
			rec := httptest.NewRecorder()
			srv.handleRelay(rec, req)

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
			}
			if got := rec.Header().Get("X-TokZip-Relay-Error"); got != "upstream-failed" {
				t.Fatalf("X-TokZip-Relay-Error = %q, want %q", got, "upstream-failed")
			}
			if !strings.Contains(rec.Body.String(), "upstream request failed; outcome unknown") {
				t.Fatalf("unexpected body: %q", rec.Body.String())
			}
			if len(srv.reconstructSem) != 0 {
				t.Fatalf("leaked reconstructSem slot on upstream error")
			}

			logged := logBuf.String()
			if !strings.Contains(logged, "[UPSTREAM-ERR]") || !strings.Contains(logged, tc.wantLog) {
				t.Fatalf("expected [UPSTREAM-ERR] containing %q, got %q", tc.wantLog, logged)
			}
			for _, secret := range tc.forbidLog {
				if strings.Contains(logged, secret) {
					t.Fatalf("secret %q leaked in log: %q", secret, logged)
				}
			}
		})
	}

	// (b) Upstream-injected X-TokZip-Relay-Error must be stripped on both 200 and origin 502.
	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
	}{
		{name: "strip-on-200", statusCode: http.StatusOK, body: "upstream-ok"},
		{name: "strip-on-origin-502", statusCode: http.StatusBadGateway, body: "origin-502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, relay := localRelay(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("X-TokZip-Relay-Error", "upstream-failed")
				w.Header().Set("X-Upstream-Kept", "yes")
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, tc.body)
			})
			resp := postRelayFrame(t, relay, relayRequest(t, http.MethodPost, []byte(`{}`), false))
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.statusCode || string(body) != tc.body {
				t.Fatalf("status=%d body=%q, want %d %q", resp.StatusCode, string(body), tc.statusCode, tc.body)
			}
			if got := resp.Header.Get("X-TokZip-Relay-Error"); got != "" {
				t.Fatalf("spoofed X-TokZip-Relay-Error leaked: %q", got)
			}
			if got := resp.Header.Get("X-Upstream-Kept"); got != "yes" {
				t.Fatalf("ordinary upstream header missing: %q", got)
			}
		})
	}
}
