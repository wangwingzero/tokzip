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
	app.defaultRelay.fastClient.Transport = transport("fast")
	app.defaultRelay.bulkClient.Transport = transport("bulk")
	app.directClient.Transport = direct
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
			newChunks := len(prepared.AllChunks) - scenario.warmChunks
			if summary.NewChunks != newChunks || summary.ReusedChunks != scenario.warmChunks || summary.HeaderDedupHit {
				test.Errorf("expected %d distinct uploads including headers, %d reused; summary=%+v", newChunks, scenario.warmChunks, summary)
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
