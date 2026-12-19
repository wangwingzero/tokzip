package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
