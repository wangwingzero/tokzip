package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/netdetect"
	"github.com/wangwingzero/tokzip/internal/protocol"
)

func newHealApp(test *testing.T, relayPost func(string, []byte) *http.Response, direct roundTripFunc) *ClientApp {
	test.Helper()
	override := filepath.Join(test.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("satellite-lossless"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(Config{OverridePath: override, UpstreamSOCKS5: "direct", RelayURL: "https://relay.test/v1/relay"}, nil)
	transport := func(lane string) roundTripFunc {
		return func(request *http.Request) (*http.Response, error) {
			defer request.Body.Close()
			frame, err := io.ReadAll(request.Body)
			if err != nil {
				test.Fatal(err)
			}
			response := relayPost(lane, frame)
			if response.Header.Get("X-TokZip-Frame") == "echo" {
				response.Header.Set("X-TokZip-Frame", request.Header.Get("X-TokZip-Frame"))
			}
			return response, nil
		}
	}
	for _, client := range app.defaultRelay.fastClients {
		client.Transport = transport("fast")
	}
	for _, client := range app.defaultRelay.bulkClients {
		client.Transport = transport("bulk")
	}
	for _, client := range app.directClients {
		client.Transport = direct
	}
	return app
}

func TestHealAfterChunkEviction(test *testing.T) {
	body := make([]byte, 128<<10)
	if _, err := rand.NewChaCha8([32]byte{1}).Read(body); err != nil {
		test.Fatal(err)
	}
	prepared, err := protocol.PreparePayload(protocol.RelayMeta{Headers: http.Header{}}, body, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	for _, scenario := range []struct {
		name       string
		capacity   int64
		lanes      []string
		warmChunks int
	}{
		{"header survives selective repair", 256 << 10, []string{"fast", "bulk"}, 0},
		{"one genuine cache hit", 256 << 10, []string{"fast", "bulk"}, 1},
		{"header evicted during repair", protocol.MaxChunkSize, []string{"fast", "bulk", "bulk"}, 0},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			cache := protocol.NewChunkCache(scenario.capacity, 0)
			for _, hash := range prepared.TextRecipe[:scenario.warmChunks] {
				cache.Put(hash, prepared.AllChunks[hash])
			}
			recipes := protocol.NewRecipeCache(4, 0)
			recipes.Put(prepared.TextRecipeID, prepared.TextRecipe)
			var lanes []string
			var wireBytes int
			app := newHealApp(test, func(lane string, frame []byte) *http.Response {
				lanes = append(lanes, lane)
				wireBytes += len(frame)
				if (lane == "bulk") != (len(frame) > FastLaneMaxFrameBytes) {
					test.Errorf("attempt %d: %d bytes on %s", len(lanes), len(frame), lane)
				}
				if len(lanes) == 3 {
					cache.Clear()
					recipes.Clear()
				}
				_, decoded, missing, err := protocol.DecodeAndReconstructV2(frame, cache, recipes)
				if err != nil {
					test.Fatal(err)
				}
				reply := httptest.NewRecorder()
				if missing.BaseMissing || len(missing.Missing) > 0 {
					reply.Header().Set("X-TokZip-Missing", "1")
					reply.WriteHeader(http.StatusPreconditionRequired)
					if err := json.NewEncoder(reply).Encode(missing); err != nil {
						test.Fatal(err)
					}
				} else if !bytes.Equal(decoded, body) {
					test.Fatal("reconstructed body differs from original")
				} else {
					reply.WriteString("relayed")
				}
				return reply.Result()
			}, func(request *http.Request) (*http.Response, error) {
				request.Body.Close()
				test.Error("unexpected direct fallback")
				return httptest.NewRecorder().Result(), nil
			})
			for _, hash := range prepared.TextRecipe {
				app.defaultRelay.known.Mark(hash)
			}
			app.defaultRelay.knownRecipes.Put(prepared.TextRecipeID, prepared.TextRecipe)
			response := httptest.NewRecorder()
			app.handleInterceptedHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)), "origin.test")
			if !slices.Equal(lanes, scenario.lanes) {
				test.Errorf("lanes=%v want %v", lanes, scenario.lanes)
			}
			if response.Code != http.StatusOK || response.Body.String() != "relayed" || len(app.history) != 1 {
				test.Fatalf("response=%d %q history=%+v", response.Code, response.Body, app.history)
			}
			summary := app.history[0]
			if summary.Lane != "bulk" {
				test.Errorf("reported lane=%q, want bulk", summary.Lane)
			}
			if summary.WireBytes != wireBytes || app.totalWireBytes.Load() != int64(wireBytes) || app.infWireBytes.Load() != int64(wireBytes) {
				test.Errorf("expected %d wire bytes; summary=%d total=%d inference=%d", wireBytes, summary.WireBytes, app.totalWireBytes.Load(), app.infWireBytes.Load())
			}
			_, bodyTotal := protocol.BodyChunkCounts(prepared, map[[32]byte]struct{}{})
			newChunks := bodyTotal - scenario.warmChunks
			if summary.NewChunks != newChunks || summary.ReusedChunks != scenario.warmChunks || summary.HeaderDedupHit {
				test.Errorf("expected %d distinct body uploads, %d reused; summary=%+v", newChunks, scenario.warmChunks, summary)
			}
			if app.totalChunksNew.Load() != int64(newChunks) || app.totalChunksHit.Load() != int64(scenario.warmChunks) || app.headerDedupHit.Load() != 0 {
				test.Errorf("aggregate new=%d reused=%d header hits=%d", app.totalChunksNew.Load(), app.totalChunksHit.Load(), app.headerDedupHit.Load())
			}
			warm := int64(min(scenario.warmChunks, 1))
			if app.warmReqs.Load() != warm || app.warmWireBytes.Load() != warm*int64(wireBytes) || app.warmRawBytes.Load() != warm*int64(len(body)) {
				test.Errorf("warm requests=%d wire=%d raw=%d", app.warmReqs.Load(), app.warmWireBytes.Load(), app.warmRawBytes.Load())
			}
		})
	}
}

func TestHeaderOnlyDedupDoesNotCountAsWarm(test *testing.T) {
	headers := http.Header{
		"Authorization": {"Bearer header-only-test"},
		"Content-Type":  {"application/json"},
	}
	cache := protocol.NewChunkCache(256<<10, 0)
	recipes := protocol.NewRecipeCache(4, 0)
	calls := 0
	app := newHealApp(test, func(lane string, frame []byte) *http.Response {
		calls++
		_, decoded, missing, err := protocol.DecodeAndReconstructV2(frame, cache, recipes)
		if err != nil {
			test.Fatal(err)
		}
		reply := httptest.NewRecorder()
		if missing.BaseMissing || len(missing.Missing) > 0 {
			reply.Header().Set("X-TokZip-Missing", "1")
			reply.WriteHeader(http.StatusPreconditionRequired)
			if err := json.NewEncoder(reply).Encode(missing); err != nil {
				test.Fatal(err)
			}
		} else if len(decoded) != 0 {
			test.Fatalf("expected empty body, got %d bytes", len(decoded))
		} else {
			reply.WriteString("ok")
		}
		return reply.Result()
	}, func(request *http.Request) (*http.Response, error) {
		request.Body.Close()
		test.Error("unexpected direct fallback")
		return httptest.NewRecorder().Result(), nil
	})

	for i := 0; i < 2; i++ {
		request := httptest.NewRequest(http.MethodPost, "/v1/usage", nil)
		request.Header = headers.Clone()
		response := httptest.NewRecorder()
		app.handleInterceptedHTTP(response, request, "origin.test")
		if response.Code != http.StatusOK || response.Body.String() != "ok" {
			test.Fatalf("request %d: response=%d body=%q", i+1, response.Code, response.Body.String())
		}
	}

	if calls != 2 {
		test.Fatalf("expected 2 relay attempts, got %d", calls)
	}
	if app.headerDedupHit.Load() != 1 {
		test.Fatalf("expected one header dedup hit, got %d", app.headerDedupHit.Load())
	}
	if app.totalChunksHit.Load() != 0 || app.totalChunksNew.Load() != 0 {
		test.Fatalf("header-only requests must not count as body chunks: hit=%d new=%d", app.totalChunksHit.Load(), app.totalChunksNew.Load())
	}
	if app.warmReqs.Load() != 0 || app.warmRawBytes.Load() != 0 || app.warmWireBytes.Load() != 0 {
		test.Fatalf("header-only requests must not count as warm: reqs=%d raw=%d wire=%d", app.warmReqs.Load(), app.warmRawBytes.Load(), app.warmWireBytes.Load())
	}
	if len(app.history) != 2 {
		test.Fatalf("expected 2 history entries, got %d", len(app.history))
	}
	second := app.history[1]
	if !second.HeaderDedupHit || second.ReusedChunks != 0 || second.NewChunks != 0 {
		test.Fatalf("unexpected second header-only summary: %+v", second)
	}
	stats := app.statsSnapshot(10)
	if pct, _ := stats["chunk_hit_percent"].(float64); pct != 0 {
		test.Fatalf("expected body chunk hit percent 0, got %.2f", pct)
	}
}

func TestUnmarked428ClearsHintsWithoutReplay(test *testing.T) {
	attempts := 0
	app := newHealApp(test, func(lane string, frame []byte) *http.Response {
		attempts++
		reply := httptest.NewRecorder()
		reply.WriteHeader(http.StatusPreconditionRequired)
		reply.WriteString("precondition required")
		return reply.Result()
	}, func(request *http.Request) (*http.Response, error) {
		test.Fatal("unmarked 428 must not cause a direct retry")
		return nil, nil
	})
	known := [32]byte{3}
	app.defaultRelay.known.Mark(known)
	app.defaultRelay.knownRecipes.Put(known, [][32]byte{known})
	response := httptest.NewRecorder()
	app.handleInterceptedHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte("{}"))), "origin.test")
	if attempts != 1 || response.Code != 428 || response.Body.String() != "precondition required" {
		test.Fatalf("attempts=%d status=%d body=%q", attempts, response.Code, response.Body)
	}
	if app.defaultRelay.known.Has(known) || app.defaultRelay.knownRecipes.Len() != 0 {
		test.Fatal("next request would still reference the old relay cache")
	}
}

func TestHealRelay413RequiresBypassMarker(test *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(bytes.Repeat([]byte("original request"), 10000)); err != nil {
		test.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		test.Fatal(err)
	}
	for _, scenario := range []struct {
		name       string
		marker     string
		receipt    string
		directHits int
		status     int
		body       string
	}{
		{"relay refused before forwarding", "1", "echo", 1, http.StatusOK, "direct result"},
		{"origin refused", "", "", 0, http.StatusRequestEntityTooLarge, "too large"},
		{"old relay without receipt", "1", "", 0, http.StatusRequestEntityTooLarge, "too large"},
		{"receipt for another upload", "1", "unrelated", 0, http.StatusRequestEntityTooLarge, "too large"},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			var relayHits, directHits int
			app := newHealApp(test, func(lane string, frame []byte) *http.Response {
				relayHits++
				reply := httptest.NewRecorder()
				if scenario.marker != "" {
					reply.Header().Set("X-TokZip-Bypass", scenario.marker)
				}
				if scenario.receipt != "" {
					reply.Header().Set("X-TokZip-Frame", scenario.receipt)
				}
				reply.Header().Set("Retry-After", "15")
				reply.WriteHeader(http.StatusRequestEntityTooLarge)
				reply.WriteString("too large")
				return reply.Result()
			}, func(request *http.Request) (*http.Response, error) {
				directHits++
				defer request.Body.Close()
				body, err := io.ReadAll(request.Body)
				if err != nil || !bytes.Equal(body, compressed.Bytes()) || request.ContentLength != int64(compressed.Len()) {
					test.Fatalf("direct request lost original gzip body: %d bytes, err=%v", len(body), err)
				}
				if request.Method != http.MethodPost || request.URL.String() != "https://origin.test/v1/responses?stream=true" || request.Header.Get("Content-Encoding") != "gzip" || request.Header.Get("X-Request-Tag") != "tag" {
					test.Fatalf("direct request changed: %s %s %v", request.Method, request.URL, request.Header)
				}
				reply := httptest.NewRecorder()
				reply.WriteString("direct result")
				return reply.Result(), nil
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses?stream=true", bytes.NewReader(compressed.Bytes()))
			request.Header.Set("Content-Encoding", "gzip")
			request.Header.Set("X-Request-Tag", "tag")
			response := httptest.NewRecorder()
			app.handleInterceptedHTTP(response, request, "origin.test")
			if relayHits != 1 || directHits != scenario.directHits || response.Code != scenario.status || response.Body.String() != scenario.body || response.Header().Get("X-TokZip-Bypass") != "" || response.Header().Get("X-TokZip-Frame") != "" {
				test.Errorf("relay=%d direct=%d response=%d %q headers=%v", relayHits, directHits, response.Code, response.Body, response.Header())
			}
			if (response.Header().Get("Retry-After") == "15") != (scenario.directHits == 0) {
				test.Errorf("unexpected response headers: %v", response.Header())
			}
			if app.defaultRelay.circuitUntil.Load() != 0 || app.failOpenReqs.Load() != 0 {
				test.Error("413 must not trip the circuit breaker")
			}
			if scenario.directHits == 1 && (app.accelReqs.Load() != 0 || app.defaultRelay.knownRecipes.Len() != 0) {
				test.Error("refused frame was counted or remembered as relayed")
			}
		})
	}
}

func TestHealPreservesKnownOnSecondRetry(test *testing.T) {
	body := make([]byte, 128<<10)
	if _, err := rand.NewChaCha8([32]byte{7}).Read(body); err != nil {
		test.Fatal(err)
	}
	prepared, err := protocol.PreparePayload(protocol.RelayMeta{Method: "POST", Target: "https://origin.test/v1/responses", Headers: http.Header{}}, body, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	if len(prepared.TextRecipe) < 4 {
		test.Fatalf("expected multiple chunks, got %d", len(prepared.TextRecipe))
	}
	cache := protocol.NewChunkCache(512<<10, 0)
	recipes := protocol.NewRecipeCache(4, 0)
	missingA := prepared.TextRecipe[0]
	missingB := prepared.TextRecipe[1]
	for h, data := range prepared.AllChunks {
		if h != missingA && h != missingB {
			cache.Put(h, data)
		}
	}
	attempts := 0
	app := newHealApp(test, func(lane string, frame []byte) *http.Response {
		attempts++
		reply := httptest.NewRecorder()
		switch attempts {
		case 1:
			reply.Header().Set("X-TokZip-Missing", "1")
			reply.WriteHeader(http.StatusPreconditionRequired)
			if err := json.NewEncoder(reply).Encode(protocol.MissingResp{Missing: [][32]byte{missingA}}); err != nil {
				test.Fatal(err)
			}
		case 2:
			reply.Header().Set("X-TokZip-Missing", "1")
			reply.WriteHeader(http.StatusPreconditionRequired)
			if err := json.NewEncoder(reply).Encode(protocol.MissingResp{Missing: [][32]byte{missingB}}); err != nil {
				test.Fatal(err)
			}
		default:
			_, decoded, missing, err := protocol.DecodeAndReconstructV2(frame, cache, recipes)
			if err != nil {
				test.Fatal(err)
			}
			if missing.BaseMissing || len(missing.Missing) > 0 {
				test.Fatalf("unexpected missing on final attempt: %+v", missing)
			}
			if !bytes.Equal(decoded, body) {
				test.Fatal("reconstructed body differs")
			}
			reply.WriteString("relayed")
		}
		return reply.Result()
	}, func(request *http.Request) (*http.Response, error) {
		test.Fatal("unexpected direct fallback")
		return nil, nil
	})
	for _, h := range prepared.TextRecipe {
		app.defaultRelay.known.Mark(h)
	}
	app.defaultRelay.known.Mark(prepared.HeaderHash)
	response := httptest.NewRecorder()
	app.handleInterceptedHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)), "origin.test")
	if response.Code != http.StatusOK || response.Body.String() != "relayed" {
		test.Fatalf("status=%d body=%q", response.Code, response.Body)
	}
	if attempts != 3 {
		test.Fatalf("expected 3 attempts, got %d", attempts)
	}
	summary := app.history[0]
	wantReused := len(prepared.TextRecipe) - 2
	if summary.ReusedChunks != wantReused || summary.NewChunks != 2 || !summary.HeaderDedupHit {
		test.Fatalf("expected %d reused chunks (Known preserved on retry), got %+v", wantReused, summary)
	}
}

func TestRelayed4xxRecordsStats(test *testing.T) {
	body := []byte(strings.Repeat("relayed-error-body-", 512))
	prepared, err := protocol.PreparePayload(protocol.RelayMeta{Method: "POST", Target: "https://origin.test/v1/messages", Headers: http.Header{}}, body, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	app := newHealApp(test, func(lane string, frame []byte) *http.Response {
		reply := httptest.NewRecorder()
		reply.WriteHeader(http.StatusTooManyRequests)
		reply.WriteString("rate limited")
		return reply.Result()
	}, func(request *http.Request) (*http.Response, error) {
		test.Fatal("unexpected direct fallback")
		return nil, nil
	})
	app.defaultRelay.known.Mark(prepared.HeaderHash)
	for _, h := range prepared.TextRecipe {
		app.defaultRelay.known.Mark(h)
	}
	response := httptest.NewRecorder()
	app.handleInterceptedHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body)), "origin.test")
	if response.Code != http.StatusTooManyRequests {
		test.Fatalf("status=%d", response.Code)
	}
	if len(app.history) != 1 {
		test.Fatalf("history=%d", len(app.history))
	}
	summary := app.history[0]
	if !summary.HeaderDedupHit || summary.ReusedChunks == 0 || summary.NewChunks != 0 {
		test.Fatalf("expected dedup/reuse stats on relayed 429, got %+v", summary)
	}
}

func TestWarmStatsExcludeFrameOverhead(test *testing.T) {
	tiny := []byte(`{"ok":true}`)
	tinyPrep, err := protocol.PreparePayload(protocol.RelayMeta{Method: "POST", Target: "https://origin.test/v1/messages", Headers: http.Header{}}, tiny, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	cache := protocol.NewChunkCache(256<<10, 0)
	recipes := protocol.NewRecipeCache(4, 0)
	app := newHealApp(test, func(lane string, frame []byte) *http.Response {
		_, decoded, missing, err := protocol.DecodeAndReconstructV2(frame, cache, recipes)
		if err != nil {
			test.Fatal(err)
		}
		reply := httptest.NewRecorder()
		if missing.BaseMissing || len(missing.Missing) > 0 {
			test.Fatalf("unexpected missing: %+v", missing)
		}
		if !bytes.Equal(decoded, tiny) {
			test.Fatalf("decoded=%q", decoded)
		}
		reply.WriteString("ok")
		return reply.Result()
	}, func(request *http.Request) (*http.Response, error) {
		test.Fatal("unexpected direct fallback")
		return nil, nil
	})
	for h, data := range tinyPrep.AllChunks {
		cache.Put(h, data)
		app.defaultRelay.known.Mark(h)
	}
	rec := httptest.NewRecorder()
	app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(tiny)), "origin.test")
	if rec.Code != 200 {
		test.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if app.warmReqs.Load() != 0 {
		test.Fatalf("tiny reused request with wire>=raw should not inflate warm savings: reqs=%d raw=%d wire=%d", app.warmReqs.Load(), app.warmRawBytes.Load(), app.warmWireBytes.Load())
	}
}

func makeInlinePNGPayload(test *testing.T, w, h int) []byte {
	test.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	noise := make([]byte, w*h*3)
	if _, err := rand.NewChaCha8([32]byte{9}).Read(noise); err != nil {
		test.Fatal(err)
	}
	idx := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			base := uint8(((x / 8) + (y / 8)) % 256)
			if y%32 < 4 && x%16 < 12 {
				base = 20
			}
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((int(base) + int(noise[idx]%35)) & 0xff),
				G: uint8((int(base) + int(noise[idx+1]%35)) & 0xff),
				B: uint8((int(base) + int(noise[idx+2]%35)) & 0xff),
				A: 255,
			})
			idx += 3
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		test.Fatal(err)
	}
	doc := map[string]any{
		"request": map[string]any{
			"contents": []any{
				map[string]any{
					"role": "user",
					"parts": []any{
						map[string]any{"text": strings.Repeat("tokzip-imgslim-mode-check-", 100)},
						map[string]any{
							"inlineData": map[string]any{
								"mimeType": "image/png",
								"data":     base64.StdEncoding.EncodeToString(pngBuf.Bytes()),
							},
						},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		test.Fatal(err)
	}
	if len(raw) < DefaultBroadbandMinBytes {
		test.Fatalf("expected inline PNG payload >= %d bytes, got %d", DefaultBroadbandMinBytes, len(raw))
	}
	return raw
}

func TestImageSlimBroadbandMode(test *testing.T) {
	payload := makeInlinePNGPayload(test, 760, 580)
	for _, tc := range []struct {
		name          string
		mode          string
		slimEnabled   bool
		slimBroadband bool
		wantActive    bool
	}{
		{"broadband enabled", "broadband-dedup", true, true, true},
		{"broadband disabled", "broadband-dedup", true, false, false},
		{"broadband master off", "broadband-dedup", false, true, false},
		{"satellite ignores broadband flag off", "satellite", true, false, true},
		{"satellite enabled", "satellite", true, true, true},
		{"metered stays lossless", "metered", true, true, false},
		{"satellite-lossless stays lossless", "satellite-lossless", true, true, false},
	} {
		test.Run(tc.name, func(test *testing.T) {
			override := filepath.Join(test.TempDir(), "mode.override")
			if err := os.WriteFile(override, []byte(tc.mode), 0o600); err != nil {
				test.Fatal(err)
			}
			app := NewClientApp(Config{
				OverridePath:       override,
				UpstreamSOCKS5:     "direct",
				RelayURL:           "https://relay.test/v1/relay",
				ImageSlimEnabled:   tc.slimEnabled,
				ImageSlimBroadband: tc.slimBroadband,
			}, nil)
			cache := protocol.NewChunkCache(8<<20, 0)
			recipes := protocol.NewRecipeCache(16, 0)
			var decodedLen atomic.Int64
			tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				frame, err := io.ReadAll(req.Body)
				if err != nil {
					test.Fatal(err)
				}
				_, decoded, missing, err := protocol.DecodeAndReconstructV2(frame, cache, recipes)
				if err != nil || missing.BaseMissing || len(missing.Missing) > 0 {
					test.Fatalf("decode failed: err=%v missing=%+v", err, missing)
				}
				decodedLen.Store(int64(len(decoded)))
				reply := httptest.NewRecorder()
				reply.WriteString("ok")
				return reply.Result(), nil
			})
			for _, c := range app.defaultRelay.fastClients {
				c.Transport = tr
			}
			for _, c := range app.defaultRelay.bulkClients {
				c.Transport = tr
			}
			for _, c := range app.directClients {
				c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					test.Fatal("unexpected direct fallback")
					return nil, nil
				})
			}

			snap := app.statsSnapshot(10)
			if snap["image_slim_broadband"] != tc.slimBroadband || snap["image_slim_active"] != tc.wantActive {
				test.Fatalf("statsSnapshot broadband=%v active=%v, want %v/%v",
					snap["image_slim_broadband"], snap["image_slim_active"], tc.slimBroadband, tc.wantActive)
			}

			rec := httptest.NewRecorder()
			app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload)), "origin.test")
			if rec.Code != http.StatusOK {
				test.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
			}
			if len(app.history) != 1 {
				test.Fatalf("history len=%d", len(app.history))
			}
			slimmed := app.history[0].SlimmedImgs
			if tc.wantActive {
				if slimmed <= 0 || decodedLen.Load() >= int64(len(payload)) {
					test.Fatalf("expected PNG slimming active: slimmed=%d decoded=%d raw=%d", slimmed, decodedLen.Load(), len(payload))
				}
			} else {
				if slimmed != 0 || decodedLen.Load() != int64(len(payload)) {
					test.Fatalf("expected lossless PNG: slimmed=%d decoded=%d raw=%d", slimmed, decodedLen.Load(), len(payload))
				}
			}
		})
	}
}

func dialRefusedRoundTrip(errMsg string) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.GetConn != nil {
			trace.GetConn(req.URL.Host)
		}
		return nil, errors.New(errMsg)
	}
}

func attachRelayTransport(relay *relayRuntime, tr http.RoundTripper) {
	for _, c := range relay.fastClients {
		c.Transport = tr
	}
	for _, c := range relay.bulkClients {
		c.Transport = tr
	}
}

func TestCircuitBreakerDistinguishesErrorsAndThreshold(test *testing.T) {
	// 1. After-submit io.ErrUnexpectedEOF and real ResponseHeaderTimeout return 502 and never trip or increment consecFailures.
	for _, kind := range []string{"unexpected-eof", "response-header-timeout"} {
		test.Run(kind, func(test *testing.T) {
			app := newHealApp(test, nil, func(req *http.Request) (*http.Response, error) {
				test.Fatal("submitted POST must not replay direct")
				return nil, nil
			})
			if kind == "unexpected-eof" {
				tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					if _, err := io.Copy(io.Discard, req.Body); err != nil {
						test.Fatal(err)
					}
					if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteRequest != nil {
						trace.WroteRequest(httptrace.WroteRequestInfo{})
					}
					return nil, io.ErrUnexpectedEOF
				})
				attachRelayTransport(app.defaultRelay, tr)
			} else {
				slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					time.Sleep(150 * time.Millisecond)
					w.WriteHeader(http.StatusOK)
				}))
				defer slowSrv.Close()
				app.defaultRelay.profile.RelayURL = slowSrv.URL + "/v1/relay"
				tr := &http.Transport{ResponseHeaderTimeout: 35 * time.Millisecond}
				defer tr.CloseIdleConnections()
				attachRelayTransport(app.defaultRelay, tr)
			}
			for i := 0; i < 4; i++ {
				rec := httptest.NewRecorder()
				app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"ok":true}`)), "origin.test")
				if rec.Code != http.StatusBadGateway {
					test.Fatalf("attempt %d: status=%d want 502", i+1, rec.Code)
				}
				if app.defaultRelay.circuitUntil.Load() != 0 || app.defaultRelay.consecFailures.Load() != 0 {
					test.Fatalf("attempt %d: %s must not trip breaker or count failure (until=%d consec=%d)",
						i+1, kind, app.defaultRelay.circuitUntil.Load(), app.defaultRelay.consecFailures.Load())
				}
			}
		})
	}

	// 2. Threshold=3 for errNotSubmitted, reset on success, ~15s open duration.
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var directCalls atomic.Int64
	app := newHealApp(test, nil, func(req *http.Request) (*http.Response, error) {
		directCalls.Add(1)
		reply := httptest.NewRecorder()
		reply.WriteString("direct-ok")
		return reply.Result(), nil
	})
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if shouldFail.Load() {
			return dialRefusedRoundTrip("connect refused")(req)
		}
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		reply := httptest.NewRecorder()
		reply.WriteString("relay-ok")
		return reply.Result(), nil
	})
	attachRelayTransport(app.defaultRelay, tr)

	doReq := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"hi":1}`)), "origin.test")
		return rec
	}

	for i := 1; i <= 2; i++ {
		rec := doReq()
		if rec.Code != http.StatusOK || rec.Body.String() != "direct-ok" {
			test.Fatalf("fail %d: unexpected response %d %q", i, rec.Code, rec.Body.String())
		}
		if app.defaultRelay.circuitUntil.Load() != 0 || int(app.defaultRelay.consecFailures.Load()) != i {
			test.Fatalf("fail %d: until=%d consec=%d want 0/%d", i, app.defaultRelay.circuitUntil.Load(), app.defaultRelay.consecFailures.Load(), i)
		}
	}

	// Success resets consecFailures back to 0.
	shouldFail.Store(false)
	if rec := doReq(); rec.Code != http.StatusOK || rec.Body.String() != "relay-ok" {
		test.Fatalf("recovery request failed: %d %q", rec.Code, rec.Body.String())
	}
	if app.defaultRelay.consecFailures.Load() != 0 || app.defaultRelay.circuitUntil.Load() != 0 {
		test.Fatalf("expected reset after success, got consec=%d until=%d", app.defaultRelay.consecFailures.Load(), app.defaultRelay.circuitUntil.Load())
	}

	// 3 consecutive errNotSubmitted trip ~15s circuit breaker.
	shouldFail.Store(true)
	for i := 1; i <= 3; i++ {
		rec := doReq()
		if rec.Code != http.StatusOK || rec.Body.String() != "direct-ok" {
			test.Fatalf("consecutive fail %d: unexpected response %d %q", i, rec.Code, rec.Body.String())
		}
		if i < 3 {
			if app.defaultRelay.circuitUntil.Load() != 0 || int(app.defaultRelay.consecFailures.Load()) != i {
				test.Fatalf("consecutive fail %d: until=%d consec=%d want 0/%d", i, app.defaultRelay.circuitUntil.Load(), app.defaultRelay.consecFailures.Load(), i)
			}
		} else {
			rem := time.Until(time.Unix(0, app.defaultRelay.circuitUntil.Load()))
			if rem <= 10*time.Second || rem > 16*time.Second {
				test.Fatalf("expected circuit open ~15s, got %v", rem)
			}
			if app.defaultRelay.consecFailures.Load() != 0 {
				test.Fatalf("expected consecFailures reset on trip, got %d", app.defaultRelay.consecFailures.Load())
			}
		}
	}
	if directCalls.Load() != 5 {
		test.Fatalf("expected 5 fail-open direct calls, got %d", directCalls.Load())
	}

	// 3. Concurrency safety: 30 concurrent failures trigger exactly 10 trips.
	var unit relayRuntime
	now := time.Now()
	var trips atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if unit.recordConnectFailure(now) {
				trips.Add(1)
			}
		}()
	}
	wg.Wait()
	if trips.Load() != 10 || unit.consecFailures.Load() != 0 {
		test.Fatalf("concurrent trips=%d consec=%d, want 10/0", trips.Load(), unit.consecFailures.Load())
	}
}

func TestCircuitBreakerFailoverToPublicDefaultOnly(test *testing.T) {
	override := filepath.Join(test.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("auto"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:      override,
		UpstreamSOCKS5:    "direct",
		BroadbandMinBytes: 1,
		Relays: []RelayProfile{
			{
				Name:           "aws-sg",
				MatchHosts:     []string{"aws.example.test"},
				RelayURL:       "https://aws.invalid/v1/relay",
				BroadbandDedup: true,
				Default:        false,
			},
			{
				Name:           "hk-cn2",
				MatchHosts:     []string{"hk.example.test"},
				RelayURL:       "https://hk.invalid/v1/relay",
				BroadbandDedup: true,
				Default:        true,
			},
		},
	}, nil)
	awsRelay, hkRelay := app.relays[0], app.relays[1]

	var awsHits, hkHits, directHits atomic.Int64
	var awsDown, hkDown atomic.Bool
	awsDown.Store(true)
	attachRelayTransport(awsRelay, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		awsHits.Add(1)
		if awsDown.Load() {
			return dialRefusedRoundTrip("aws unreachable")(req)
		}
		reply := httptest.NewRecorder()
		reply.WriteString("via-aws")
		return reply.Result(), nil
	}))
	attachRelayTransport(hkRelay, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hkHits.Add(1)
		if hkDown.Load() {
			return dialRefusedRoundTrip("hk unreachable")(req)
		}
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		reply := httptest.NewRecorder()
		reply.WriteString("via-hk")
		return reply.Result(), nil
	}))
	for _, c := range app.directClients {
		c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			directHits.Add(1)
			reply := httptest.NewRecorder()
			reply.WriteString("via-direct")
			return reply.Result(), nil
		})
	}

	doReq := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"msg":"hello"}`)), "origin.test")
		return rec
	}

	// aws-sg (non-Default) fails -> single-request hot failover to hk-cn2 (Default + BroadbandDedup).
	app.setActiveProxyHost("aws.example.test")
	for i := 1; i <= 3; i++ {
		rec := doReq()
		if rec.Code != http.StatusOK || rec.Body.String() != "via-hk" {
			test.Fatalf("req %d: expected seamless failover to hk-cn2, got %d %q", i, rec.Code, rec.Body.String())
		}
		last := app.history[len(app.history)-1]
		if last.Via != "relay:hk-cn2" {
			test.Fatalf("req %d: expected via=relay:hk-cn2, got %q", i, last.Via)
		}
	}
	if app.failOpenReqs.Load() != 0 || directHits.Load() != 0 {
		test.Fatalf("expected zero fail-open during hot failover: failOpen=%d direct=%d", app.failOpenReqs.Load(), directHits.Load())
	}
	rem := time.Until(time.Unix(0, awsRelay.circuitUntil.Load()))
	if rem <= 10*time.Second || rem > 16*time.Second {
		test.Fatalf("expected aws-sg circuit open ~15s, got %v", rem)
	}
	snap := app.statsSnapshot(10)
	if snap["active_relay"] != "hk-cn2" || snap["relay_healthy"] != true || snap["circuit_failover_active"] != true || snap["circuit_open_rem_sec"].(int64) != 0 {
		test.Fatalf("unexpected failover statsSnapshot: %+v", snap)
	}

	// 4th request skips open aws-sg and goes straight to hk-cn2.
	prevAws := awsHits.Load()
	rec4 := doReq()
	if rec4.Code != http.StatusOK || rec4.Body.String() != "via-hk" || awsHits.Load() != prevAws {
		test.Fatalf("req 4: expected skip aws-sg to hk-cn2, got code=%d body=%q awsHits=%d->%d", rec4.Code, rec4.Body.String(), prevAws, awsHits.Load())
	}

	// Now hk-cn2 (Default) fails and trips: must NEVER dial non-Default aws-sg!
	awsDown.Store(false)
	hkDown.Store(true)
	awsBefore := awsHits.Load()
	app.setActiveProxyHost("hk.example.test")
	for i := 1; i <= 3; i++ {
		rec := doReq()
		if rec.Code != http.StatusOK || rec.Body.String() != "via-direct" {
			test.Fatalf("hk fail %d: expected fail-open direct, got %d %q", i, rec.Code, rec.Body.String())
		}
	}
	if awsHits.Load() != awsBefore {
		test.Fatalf("hk-cn2 failure must NEVER dial non-Default aws-sg (hits %d -> %d)", awsBefore, awsHits.Load())
	}
	if remHK := time.Until(time.Unix(0, hkRelay.circuitUntil.Load())); remHK <= 10*time.Second || remHK > 16*time.Second {
		test.Fatalf("expected hk-cn2 circuit open ~15s, got %v", remHK)
	}
	// Once hk-cn2 is circuit-open, request safely falls back to direct-bypass without dialing aws-sg.
	recBypass := doReq()
	if recBypass.Code != http.StatusOK || recBypass.Body.String() != "via-direct" || awsHits.Load() != awsBefore {
		test.Fatalf("hk open: expected direct-bypass without aws-sg, got %d %q aws=%d->%d", recBypass.Code, recBypass.Body.String(), awsBefore, awsHits.Load())
	}
	if last := app.history[len(app.history)-1]; last.Via != "direct-bypass" {
		test.Fatalf("expected direct-bypass when hk-cn2 circuit open, got %q", last.Via)
	}
	snapHK := app.statsSnapshot(10)
	if snapHK["active_relay"] != "hk-cn2" || snapHK["relay_healthy"] != false || snapHK["circuit_failover_active"] != false || snapHK["circuit_open_rem_sec"].(int64) <= 0 {
		test.Fatalf("unexpected hk-cn2 open statsSnapshot: %+v", snapHK)
	}
	if op, _ := app.resolveOperationalRelay(netdetect.ModeBroadbandDedup, hkRelay, time.Now()); op != nil {
		test.Fatalf("expected nil operational relay when default hk-cn2 is open, got %s", op.profile.Name)
	}

	// Verify BroadbandDedup=false default relay is rejected for ModeBroadbandDedup fallback.
	noBBApp := NewClientApp(Config{
		OverridePath:   override,
		UpstreamSOCKS5: "direct",
		Relays: []RelayProfile{
			{Name: "aws-sg", MatchHosts: []string{"aws.example.test"}, BroadbandDedup: true, Default: false},
			{Name: "hk-sat", MatchHosts: []string{"hk.example.test"}, BroadbandDedup: false, Default: true},
		},
	}, nil)
	if fb := noBBApp.fallbackRelayFor(noBBApp.relays[0], netdetect.ModeBroadbandDedup, time.Now()); fb != nil {
		test.Fatalf("expected nil fallback in broadband-dedup when default lacks BroadbandDedup, got %s", fb.profile.Name)
	}
	if fb := noBBApp.fallbackRelayFor(noBBApp.relays[0], netdetect.ModeSatellite, time.Now()); fb == nil || fb.profile.Name != "hk-sat" {
		test.Fatalf("expected hk-sat fallback in satellite mode, got %v", fb)
	}
}

func TestOrderedMultiDefaultRelayFailoverChain(test *testing.T) {
	override := filepath.Join(test.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("broadband-dedup"), 0o600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(Config{
		OverridePath:      override,
		UpstreamSOCKS5:    "direct",
		BroadbandMinBytes: 1,
		AutoBroadband:     true,
		Relays: []RelayProfile{
			{
				Name:           "hk-207-bigmem",
				MatchHosts:     []string{"154.40.58.116", "sg2.example.test"},
				RelayURL:       "https://bigmem.invalid/v1/relay",
				BroadbandDedup: true,
				Default:        true,
			},
			{
				Name:           "hk-cn2",
				MatchHosts:     []string{},
				RelayURL:       "https://cn2.invalid/v1/relay",
				BroadbandDedup: true,
				Default:        true,
			},
			{
				Name:           "aws-sg",
				MatchHosts:     []string{"sg2.example.test"},
				RelayURL:       "https://aws.invalid/v1/relay",
				BroadbandDedup: true,
				NodeBound:      true,
				Default:        false,
			},
		},
	}, nil)
	bigmem, cn2, awsSG := app.relays[0], app.relays[1], app.relays[2]

	if app.defaultRelay != bigmem {
		test.Fatalf("expected first public default relay hk-207-bigmem, got %v", app.defaultRelay)
	}

	// Unmatched host and sg2 host both route to hk-207-bigmem (avoiding aws-sg and hk-cn2).
	for _, host := range []string{"unknown-node.example.test", "154.40.58.116", "sg2.example.test"} {
		app.setActiveProxyHost(host)
		mode, rel := app.selectRoute(netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeBypass})
		if mode != netdetect.ModeBroadbandDedup || rel != bigmem {
			test.Fatalf("host %q (auto broadband): got %s/%v, want broadband-dedup/hk-207-bigmem", host, mode, rel)
		}
		modeM, relM := app.selectRoute(netdetect.Status{Override: "auto", EffectiveMode: netdetect.ModeMetered})
		if modeM != netdetect.ModeMetered || relM != bigmem {
			test.Fatalf("host %q (metered): got %s/%v, want metered/hk-207-bigmem", host, modeM, relM)
		}
	}

	var bigHits, cn2Hits, awsHits, directHits atomic.Int64
	var bigDown, cn2Down atomic.Bool
	attachRelayTransport(bigmem, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		bigHits.Add(1)
		if bigDown.Load() {
			return dialRefusedRoundTrip("bigmem unreachable")(req)
		}
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		reply := httptest.NewRecorder()
		reply.WriteString("via-bigmem")
		return reply.Result(), nil
	}))
	attachRelayTransport(cn2, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cn2Hits.Add(1)
		if cn2Down.Load() {
			return dialRefusedRoundTrip("cn2 unreachable")(req)
		}
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		reply := httptest.NewRecorder()
		reply.WriteString("via-cn2")
		return reply.Result(), nil
	}))
	attachRelayTransport(awsSG, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		awsHits.Add(1)
		reply := httptest.NewRecorder()
		reply.WriteString("via-aws")
		return reply.Result(), nil
	}))
	for _, c := range app.directClients {
		c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			directHits.Add(1)
			reply := httptest.NewRecorder()
			reply.WriteString("via-direct")
			return reply.Result(), nil
		})
	}

	doReq := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"msg":"swarm"}`)), "origin.test")
		return rec
	}

	// 1. Healthy primary: routes to hk-207-bigmem.
	app.setActiveProxyHost("154.40.58.116")
	if rec := doReq(); rec.Code != http.StatusOK || rec.Body.String() != "via-bigmem" {
		test.Fatalf("healthy primary: got %d %q", rec.Code, rec.Body.String())
	}

	// 2. Primary hk-207-bigmem fails 3x -> seamless single-request failover to secondary default hk-cn2 (0 fail-open).
	bigDown.Store(true)
	for i := 1; i <= 3; i++ {
		rec := doReq()
		if rec.Code != http.StatusOK || rec.Body.String() != "via-cn2" {
			test.Fatalf("failover %d: got %d %q, want 200 via-cn2", i, rec.Code, rec.Body.String())
		}
		if last := app.history[len(app.history)-1]; last.Via != "relay:hk-cn2" {
			test.Fatalf("failover %d: via=%q, want relay:hk-cn2", i, last.Via)
		}
	}
	if app.failOpenReqs.Load() != 0 || directHits.Load() != 0 || awsHits.Load() != 0 {
		test.Fatalf("unexpected fail-open or aws hits: failOpen=%d direct=%d aws=%d", app.failOpenReqs.Load(), directHits.Load(), awsHits.Load())
	}
	snap := app.statsSnapshot(10)
	if snap["active_relay"] != "hk-cn2" || snap["relay_healthy"] != true || snap["circuit_failover_active"] != true || snap["circuit_open_rem_sec"].(int64) != 0 {
		test.Fatalf("unexpected failover statsSnapshot: %+v", snap)
	}

	// 3. 4th request skips circuit-open hk-207-bigmem and goes straight to hk-cn2.
	prevBig := bigHits.Load()
	if rec := doReq(); rec.Code != http.StatusOK || rec.Body.String() != "via-cn2" || bigHits.Load() != prevBig {
		test.Fatalf("while open: code=%d body=%q bigHits=%d->%d", rec.Code, rec.Body.String(), prevBig, bigHits.Load())
	}

	// 4. Secondary hk-cn2 ALSO fails -> falls open to direct 10808 and NEVER dials aws-sg.
	cn2Down.Store(true)
	for i := 1; i <= 3; i++ {
		rec := doReq()
		if rec.Code != http.StatusOK || rec.Body.String() != "via-direct" {
			test.Fatalf("double-down %d: got %d %q, want 200 via-direct", i, rec.Code, rec.Body.String())
		}
	}
	if awsHits.Load() != 0 {
		test.Fatalf("node-bound aws-sg must never be dialed as fallback, got %d hits", awsHits.Load())
	}
	// Both defaults open -> direct-bypass without dialing any relay.
	prevBig, prevCN2 := bigHits.Load(), cn2Hits.Load()
	if rec := doReq(); rec.Code != http.StatusOK || rec.Body.String() != "via-direct" || bigHits.Load() != prevBig || cn2Hits.Load() != prevCN2 || awsHits.Load() != 0 {
		test.Fatalf("both open: expected direct-bypass with 0 relay hits, got %d %q big=%d->%d cn2=%d->%d aws=%d",
			rec.Code, rec.Body.String(), prevBig, bigHits.Load(), prevCN2, cn2Hits.Load(), awsHits.Load())
	}
	if last := app.history[len(app.history)-1]; last.Via != "direct-bypass" {
		test.Fatalf("both open: via=%q, want direct-bypass", last.Via)
	}

	// 5. Primary circuit expires and recovers -> traffic returns to hk-207-bigmem.
	bigDown.Store(false)
	bigmem.circuitUntil.Store(time.Now().Add(-time.Second).UnixNano())
	if rec := doReq(); rec.Code != http.StatusOK || rec.Body.String() != "via-bigmem" {
		test.Fatalf("recovery: got %d %q, want 200 via-bigmem", rec.Code, rec.Body.String())
	}

	// 6. NodeBound+Default relay is never chosen as defaultRelay or fallback; BroadbandDedup=false secondary skipped on broadband.
	guardedApp := NewClientApp(Config{
		OverridePath:   override,
		UpstreamSOCKS5: "direct",
		Relays: []RelayProfile{
			{Name: "bad-nodebound", RelayURL: "https://nb.invalid/v1/relay", BroadbandDedup: true, NodeBound: true, Default: true},
			{Name: "bigmem", RelayURL: "https://big.invalid/v1/relay", BroadbandDedup: true, Default: true},
			{Name: "sat-only-backup", RelayURL: "https://sat.invalid/v1/relay", BroadbandDedup: false, Default: true},
		},
	}, nil)
	if guardedApp.defaultRelay == nil || guardedApp.defaultRelay.profile.Name != "bigmem" {
		test.Fatalf("expected non-NodeBound bigmem as defaultRelay, got %v", guardedApp.defaultRelay)
	}
	if fb := guardedApp.fallbackRelayFor(guardedApp.defaultRelay, netdetect.ModeBroadbandDedup, time.Now()); fb != nil {
		test.Fatalf("expected nil broadband fallback when secondary lacks BroadbandDedup, got %s", fb.profile.Name)
	}
	if fb := guardedApp.fallbackRelayFor(guardedApp.defaultRelay, netdetect.ModeSatellite, time.Now()); fb == nil || fb.profile.Name != "sat-only-backup" {
		test.Fatalf("expected sat-only-backup in satellite mode, got %v", fb)
	}
}

func TestBroadbandRuntimeCircuitBreakerAndEarlyRecovery(test *testing.T) {
	newModeApp := func(mode string, relayURL string) *ClientApp {
		test.Helper()
		override := filepath.Join(test.TempDir(), "mode.override")
		if err := os.WriteFile(override, []byte(mode), 0o600); err != nil {
			test.Fatal(err)
		}
		if relayURL == "" {
			relayURL = "https://relay.test/v1/relay"
		}
		return NewClientApp(Config{
			OverridePath:      override,
			UpstreamSOCKS5:    "direct",
			BroadbandMinBytes: 1,
			RelayURL:          relayURL,
			Relays: []RelayProfile{
				{
					Name:           "hk-primary",
					RelayURL:       relayURL,
					BroadbandDedup: true,
					Default:        true,
				},
			},
		}, nil)
	}

	postWriteEOF := func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			test.Fatal(err)
		}
		if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteRequest != nil {
			trace.WroteRequest(httptrace.WroteRequestInfo{})
		}
		return nil, io.ErrUnexpectedEOF
	}

	statusReply := func(code int, relayErrHeader string, body string) roundTripFunc {
		return func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			reply := httptest.NewRecorder()
			if relayErrHeader != "" {
				reply.Header().Set("X-TokZip-Relay-Error", relayErrHeader)
			}
			reply.WriteHeader(code)
			_, _ = reply.WriteString(body)
			return reply.Result(), nil
		}
	}

	doReq := func(app *ClientApp) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		app.handleInterceptedHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"msg":"x"}`)), "origin.test")
		return rec
	}

	// 1a. In broadband-dedup, 5 consecutive post-write EOFs trip ~30s breaker -> next request falls back to direct-bypass.
	test.Run("broadband post-write EOF trips breaker and falls back to direct-bypass", func(test *testing.T) {
		app := newModeApp("broadband-dedup", "")
		var relayHits, directHits atomic.Int64
		attachRelayTransport(app.defaultRelay, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			relayHits.Add(1)
			return postWriteEOF(req)
		}))
		for _, c := range app.directClients {
			c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				directHits.Add(1)
				reply := httptest.NewRecorder()
				_, _ = reply.WriteString("via-direct")
				return reply.Result(), nil
			})
		}

		for i := 1; i <= 5; i++ {
			rec := doReq(app)
			if rec.Code != http.StatusBadGateway {
				test.Fatalf("EOF %d: got %d, want 502", i, rec.Code)
			}
			if i < 5 {
				if app.defaultRelay.circuitUntil.Load() != 0 || int(app.defaultRelay.runtimeFailures.Load()) != i {
					test.Fatalf("EOF %d: until=%d runtime=%d want 0/%d", i, app.defaultRelay.circuitUntil.Load(), app.defaultRelay.runtimeFailures.Load(), i)
				}
			} else {
				rem := time.Until(time.Unix(0, app.defaultRelay.circuitUntil.Load()))
				if rem <= 25*time.Second || rem > 31*time.Second {
					test.Fatalf("expected runtime circuit open ~30s, got %v", rem)
				}
				if app.defaultRelay.runtimeFailures.Load() != 0 {
					test.Fatalf("expected runtimeFailures reset on trip, got %d", app.defaultRelay.runtimeFailures.Load())
				}
			}
		}
		if directHits.Load() != 0 {
			test.Fatalf("post-write EOF must never replay direct, got %d direct hits", directHits.Load())
		}
		snap := app.statsSnapshot(10)
		if snap["relay_healthy"] != false || snap["circuit_open_rem_sec"].(int64) <= 0 {
			test.Fatalf("expected unhealthy snapshot with positive circuit_open_rem_sec, got %+v", snap)
		}

		// 6th request bypasses relay cleanly without looping 502.
		prevRelay := relayHits.Load()
		rec := doReq(app)
		if rec.Code != http.StatusOK || rec.Body.String() != "via-direct" || relayHits.Load() != prevRelay {
			test.Fatalf("open circuit: got %d %q relayHits=%d->%d", rec.Code, rec.Body.String(), prevRelay, relayHits.Load())
		}
		if last := app.history[len(app.history)-1]; last.Via != "direct-bypass" {
			test.Fatalf("open circuit: expected via=direct-bypass, got %q", last.Via)
		}
	})

	// 1b. In broadband-dedup, 5 consecutive ResponseHeaderTimeouts trip ~30s breaker.
	test.Run("broadband ResponseHeaderTimeout trips breaker", func(test *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(150 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer slowSrv.Close()
		app := newModeApp("broadband-dedup", slowSrv.URL+"/v1/relay")
		tr := &http.Transport{ResponseHeaderTimeout: 35 * time.Millisecond}
		defer tr.CloseIdleConnections()
		attachRelayTransport(app.defaultRelay, tr)
		for _, c := range app.directClients {
			c.Transport = statusReply(http.StatusOK, "", "direct-after-timeout")
		}
		for i := 1; i <= 5; i++ {
			if rec := doReq(app); rec.Code != http.StatusBadGateway {
				test.Fatalf("timeout %d: got %d, want 502", i, rec.Code)
			}
		}
		rem := time.Until(time.Unix(0, app.defaultRelay.circuitUntil.Load()))
		if rem <= 25*time.Second || rem > 31*time.Second {
			test.Fatalf("expected ~30s breaker after 5 timeouts, got %v", rem)
		}
		rec := doReq(app)
		if rec.Code != http.StatusOK || rec.Body.String() != "direct-after-timeout" {
			test.Fatalf("expected direct-bypass after timeout trip, got %d %q", rec.Code, rec.Body.String())
		}
	})

	// 1c. Relay 502/503/504 WITH X-TokZip-Relay-Error trip ~30s breaker and strip X-TokZip-Relay-Error.
	test.Run("broadband relay marked 502 503 504 trip breaker and strip header", func(test *testing.T) {
		app := newModeApp("broadband-dedup", "")
		seq := []struct {
			code   int
			header string
		}{
			{http.StatusBadGateway, "upstream-failed"},
			{http.StatusServiceUnavailable, "relay-overloaded"},
			{http.StatusGatewayTimeout, "relay-timeout"},
			{http.StatusBadGateway, "upstream-failed"},
			{http.StatusServiceUnavailable, "relay-overloaded"},
		}
		var idx atomic.Int32
		attachRelayTransport(app.defaultRelay, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			item := seq[int(idx.Add(1)-1)%len(seq)]
			return statusReply(item.code, item.header, "relay-err")(req)
		}))
		for _, c := range app.directClients {
			c.Transport = statusReply(http.StatusOK, "", "bypass-ok")
		}
		for i, want := range seq {
			rec := doReq(app)
			if rec.Code != want.code {
				test.Fatalf("step %d: status=%d want %d", i+1, rec.Code, want.code)
			}
			if got := rec.Header().Get("X-TokZip-Relay-Error"); got != "" {
				test.Fatalf("step %d: X-TokZip-Relay-Error leaked to client: %q", i+1, got)
			}
		}
		rem := time.Until(time.Unix(0, app.defaultRelay.circuitUntil.Load()))
		if rem <= 25*time.Second || rem > 31*time.Second {
			test.Fatalf("expected ~30s breaker after 5 relay 5xx, got %v", rem)
		}
		rec := doReq(app)
		if rec.Code != http.StatusOK || rec.Body.String() != "bypass-ok" {
			test.Fatalf("expected direct-bypass after 5xx trip, got %d %q", rec.Code, rec.Body.String())
		}
	})

	// 2. 429 / 400 / plain 500 / plain 502 reset streak and never increment; context.Canceled never increments.
	test.Run("non-relay statuses reset streak and context.Canceled ignored", func(test *testing.T) {
		app := newModeApp("broadband-dedup", "")
		for _, tc := range []struct {
			name string
			code int
		}{
			{"429", http.StatusTooManyRequests},
			{"400", http.StatusBadRequest},
			{"plain-500", http.StatusInternalServerError},
			{"plain-502", http.StatusBadGateway},
			{"plain-503", http.StatusServiceUnavailable},
			{"plain-504", http.StatusGatewayTimeout},
		} {
			attachRelayTransport(app.defaultRelay, statusReply(http.StatusBadGateway, "upstream-failed", "relay-502"))
			for i := 0; i < 4; i++ {
				_ = doReq(app)
			}
			if got := app.defaultRelay.runtimeFailures.Load(); got != 4 {
				test.Fatalf("%s setup: runtimeFailures=%d want 4", tc.name, got)
			}
			attachRelayTransport(app.defaultRelay, statusReply(tc.code, "", "origin-status"))
			rec := doReq(app)
			if rec.Code != tc.code {
				test.Fatalf("%s: got %d, want %d", tc.name, rec.Code, tc.code)
			}
			if app.defaultRelay.runtimeFailures.Load() != 0 || app.defaultRelay.circuitUntil.Load() != 0 {
				test.Fatalf("%s must reset runtimeFailures and keep breaker closed: rf=%d until=%d",
					tc.name, app.defaultRelay.runtimeFailures.Load(), app.defaultRelay.circuitUntil.Load())
			}
		}

		// Client context.Canceled must not increment runtimeFailures or open breaker.
		attachRelayTransport(app.defaultRelay, statusReply(http.StatusBadGateway, "upstream-failed", "relay-502"))
		for i := 0; i < 2; i++ {
			_ = doReq(app)
		}
		ctx, cancel := context.WithCancel(test.Context())
		cancel()
		attachRelayTransport(app.defaultRelay, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, context.Canceled
		}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"msg":"cancel"}`)).WithContext(ctx)
		app.handleInterceptedHTTP(rec, req, "origin.test")
		if app.defaultRelay.runtimeFailures.Load() != 2 || app.defaultRelay.circuitUntil.Load() != 0 {
			test.Fatalf("context.Canceled changed runtime breaker state: rf=%d until=%d",
				app.defaultRelay.runtimeFailures.Load(), app.defaultRelay.circuitUntil.Load())
		}
	})

	// 2b. Fallback relay returning relay-502 counts against fallback's runtimeFailures (not prematurely reset).
	test.Run("fallback relay runtime 502 counted without premature recordSuccess", func(test *testing.T) {
		override := filepath.Join(test.TempDir(), "mode.override")
		if err := os.WriteFile(override, []byte("broadband-dedup"), 0o600); err != nil {
			test.Fatal(err)
		}
		app := NewClientApp(Config{
			OverridePath:      override,
			UpstreamSOCKS5:    "direct",
			BroadbandMinBytes: 1,
			Relays: []RelayProfile{
				{Name: "primary", MatchHosts: []string{"p.example.test"}, RelayURL: "https://p.invalid/v1/relay", BroadbandDedup: true},
				{Name: "backup", RelayURL: "https://b.invalid/v1/relay", BroadbandDedup: true, Default: true},
			},
		}, nil)
		app.setActiveProxyHost("p.example.test")
		attachRelayTransport(app.relays[0], dialRefusedRoundTrip("primary down"))
		attachRelayTransport(app.relays[1], statusReply(http.StatusBadGateway, "upstream-failed", "backup-relay-502"))
		rec := doReq(app)
		if rec.Code != http.StatusBadGateway {
			test.Fatalf("got %d, want 502", rec.Code)
		}
		if app.relays[1].runtimeFailures.Load() != 1 {
			test.Fatalf("expected backup runtimeFailures=1, got %d", app.relays[1].runtimeFailures.Load())
		}
	})

	// 3. In satellite and metered modes, 6 consecutive post-write EOFs or relay-502s NEVER trip circuit breaker or fail open.
	for _, mode := range []string{"satellite", "metered"} {
		for _, kind := range []string{"post-write-eof", "relay-502"} {
			test.Run(mode+" never trips on "+kind, func(test *testing.T) {
				app := newModeApp(mode, "")
				var directHits atomic.Int64
				if kind == "post-write-eof" {
					attachRelayTransport(app.defaultRelay, roundTripFunc(postWriteEOF))
				} else {
					attachRelayTransport(app.defaultRelay, statusReply(http.StatusBadGateway, "upstream-failed", "relay-502"))
				}
				for _, c := range app.directClients {
					c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
						directHits.Add(1)
						return nil, errors.New("unexpected direct call")
					})
				}
				for i := 1; i <= 6; i++ {
					rec := doReq(app)
					if rec.Code != http.StatusBadGateway {
						test.Fatalf("%s %s %d: got %d, want 502", mode, kind, i, rec.Code)
					}
					if app.defaultRelay.circuitUntil.Load() != 0 || app.defaultRelay.runtimeFailures.Load() != 0 {
						test.Fatalf("%s %s %d: tripped or incremented runtime breaker (until=%d rf=%d)",
							mode, kind, i, app.defaultRelay.circuitUntil.Load(), app.defaultRelay.runtimeFailures.Load())
					}
				}
				if directHits.Load() != 0 || app.failOpenReqs.Load() != 0 {
					test.Fatalf("%s %s failed open: direct=%d failOpen=%d", mode, kind, directHits.Load(), app.failOpenReqs.Load())
				}
			})
		}
	}

	// 4. Early /healthz recovery clears open circuit only when ok=true and latency <= 3000ms.
	test.Run("early healthz recovery clears circuit only when healthy and fast", func(test *testing.T) {
		var mode atomic.Int32 // 0=fail 500, 1=ok=false, 2=slow >3000ms, 3=fast ok=true
		hzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 0:
				http.Error(w, "down", http.StatusInternalServerError)
			case 1:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false}`))
			case 2:
				time.Sleep(3150 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		}))
		defer hzSrv.Close()

		app := newModeApp("broadband-dedup", hzSrv.URL+"/v1/relay")
		var relayOK atomic.Bool
		relayTr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/healthz" {
				return hzSrv.Client().Transport.RoundTrip(req)
			}
			if !relayOK.Load() {
				return statusReply(http.StatusBadGateway, "upstream-failed", "relay-502")(req)
			}
			return statusReply(http.StatusOK, "", "via-relay")(req)
		})
		attachRelayTransport(app.defaultRelay, relayTr)
		for _, c := range app.directClients {
			c.Transport = statusReply(http.StatusOK, "", "via-direct")
		}

		// Trip circuit open.
		for i := 0; i < 5; i++ {
			_ = doReq(app)
		}
		if !app.defaultRelay.isCircuitOpen(time.Now()) {
			test.Fatal("expected circuit open after 5 relay-502s")
		}

		// Failing HTTP 500 /healthz must NOT clear circuit.
		mode.Store(0)
		item := app.probeOneRelayHealth(test.Context(), 0, app.defaultRelay)
		if item.OK || !app.defaultRelay.isCircuitOpen(time.Now()) {
			test.Fatalf("500 /healthz should not clear circuit: item=%+v open=%v", item, app.defaultRelay.isCircuitOpen(time.Now()))
		}

		// ok=false /healthz must NOT clear circuit.
		mode.Store(1)
		item = app.probeOneRelayHealth(test.Context(), 0, app.defaultRelay)
		if item.OK || !app.defaultRelay.isCircuitOpen(time.Now()) {
			test.Fatalf("ok=false /healthz should not clear circuit: item=%+v open=%v", item, app.defaultRelay.isCircuitOpen(time.Now()))
		}

		// Slow (>3000ms) ok=true /healthz must NOT clear circuit.
		mode.Store(2)
		item = app.probeOneRelayHealth(test.Context(), 0, app.defaultRelay)
		if !item.OK || item.LatencyMs <= AutoBroadbandRecoverLatencyMs || !app.defaultRelay.isCircuitOpen(time.Now()) {
			test.Fatalf("slow /healthz should not clear circuit: item=%+v open=%v", item, app.defaultRelay.isCircuitOpen(time.Now()))
		}

		// Fast ok=true /healthz started BEFORE circuitOpenedAt must NOT clear the newly opened circuit.
		mode.Store(3)
		relayOK.Store(true)
		app.defaultRelay.circuitOpenedAt.Store(time.Now().Add(time.Minute).UnixNano())
		item = app.probeOneRelayHealth(test.Context(), 0, app.defaultRelay)
		if !item.OK || !app.defaultRelay.isCircuitOpen(time.Now()) {
			test.Fatalf("stale in-flight /healthz probe must not clear newer circuit: item=%+v open=%v", item, app.defaultRelay.isCircuitOpen(time.Now()))
		}

		// Fast ok=true /healthz started AFTER circuitOpenedAt clears circuit immediately -> traffic returns to relay.
		app.defaultRelay.circuitOpenedAt.Store(time.Now().Add(-time.Second).UnixNano())
		app.defaultRelay.consecFailures.Store(2)
		app.defaultRelay.runtimeFailures.Store(3)
		item = app.probeOneRelayHealth(test.Context(), 0, app.defaultRelay)
		if !item.OK || item.LatencyMs > AutoBroadbandRecoverLatencyMs {
			test.Fatalf("expected fast ok healthz, got %+v", item)
		}
		if app.defaultRelay.isCircuitOpen(time.Now()) || app.defaultRelay.consecFailures.Load() != 0 || app.defaultRelay.runtimeFailures.Load() != 0 {
			test.Fatalf("fast /healthz failed to fully clear circuit: until=%d consec=%d rf=%d",
				app.defaultRelay.circuitUntil.Load(), app.defaultRelay.consecFailures.Load(), app.defaultRelay.runtimeFailures.Load())
		}
		rec := doReq(app)
		if rec.Code != http.StatusOK || rec.Body.String() != "via-relay" {
			test.Fatalf("expected traffic back on relay after early recovery, got %d %q", rec.Code, rec.Body.String())
		}
		if last := app.history[len(app.history)-1]; last.Via != "relay:hk-primary" {
			test.Fatalf("expected via=relay:hk-primary after recovery, got %q", last.Via)
		}
	})
}
