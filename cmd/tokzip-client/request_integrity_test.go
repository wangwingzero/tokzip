package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/netdetect"
	"github.com/wangwingzero/tokzip/internal/protocol"
)

func newIntegrityClient(test *testing.T, transport roundTripFunc) *ClientApp {
	test.Helper()
	directory := test.TempDir()
	test.Setenv("PATH", directory)
	test.Setenv("NoDefaultCurrentDirectoryInExePath", "1")
	override := filepath.Join(directory, "mode.override")
	if err := os.WriteFile(override, []byte("satellite-lossless\n"), 0600); err != nil {
		test.Fatal(err)
	}
	client := &http.Client{Transport: transport}
	relay := &relayRuntime{
		profile:      RelayProfile{Name: "mock", RelayURL: "https://relay.invalid/v1/relay"},
		known:        protocol.NewKnownSet(1024),
		knownRecipes: protocol.NewRecipeCache(16, time.Hour),
		fastClients:  []*http.Client{client},
		bulkClients:  []*http.Client{client},
	}
	return &ClientApp{
		detector:      netdetect.NewDetector(override),
		defaultRelay:  relay,
		relays:        []*relayRuntime{relay},
		directClients: []*http.Client{client},
	}
}

func integrityResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
}

func integrityRelayBody(test *testing.T, request *http.Request) io.ReadCloser {
	test.Helper()
	meta, body, missing, _, err := protocol.DecodeStreamV2(request.Body, protocol.NewChunkCache(1<<20, time.Hour), nil)
	if err != nil || missing.BaseMissing || len(missing.Missing) != 0 || body == nil {
		test.Fatalf("invalid relay payload: err=%v missing=%+v", err, missing)
	}
	if meta.Method != http.MethodPost || meta.Target != "https://origin.invalid/v1/responses" || http.Header(meta.Headers).Get("Content-Encoding") != "" {
		test.Fatalf("unexpected relay metadata: %+v", meta)
	}
	return body.NewReader()
}

func integrityGzip(test *testing.T, plain []byte) []byte {
	test.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(plain); err != nil {
		test.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		test.Fatal(err)
	}
	return compressed.Bytes()
}

func TestRequestIntegrityEncoding(test *testing.T) {
	plain := []byte(`{"input":"hello"}`)
	compressed := integrityGzip(test, plain)
	layered := integrityGzip(test, compressed)
	for _, scenario := range []struct {
		name      string
		encodings []string
		body      []byte
		relay     bool
	}{
		{"unsupported", []string{"br"}, []byte{0x0b, 0x01, 0x80, 'a', 'b', 'c', 0x03}, false},
		{"layered", []string{"gzip, gzip"}, layered, false},
		{"separate-fields", []string{"gzip", "gzip"}, layered, false},
		{"bad-header", []string{"gzip"}, []byte("not gzip"), false},
		{"truncated-trailer", []string{"gzip"}, compressed[:len(compressed)-1], false},
		{"valid-gzip", []string{"gzip"}, compressed, true},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			calls := 0
			app := newIntegrityClient(test, func(outgoing *http.Request) (*http.Response, error) {
				calls++
				defer outgoing.Body.Close()
				body, expected := outgoing.Body, scenario.body
				if scenario.relay {
					if outgoing.URL.Host != "relay.invalid" {
						test.Fatalf("normal gzip bypassed relay: %s", outgoing.URL)
					}
					body, expected = integrityRelayBody(test, outgoing), plain
					defer body.Close()
				} else if outgoing.URL.Host != "origin.invalid" || !slices.Equal(outgoing.Header.Values("Content-Encoding"), scenario.encodings) {
					test.Fatalf("expected direct request with original encoding, got host=%q encoding=%q", outgoing.URL.Host, outgoing.Header.Values("Content-Encoding"))
				}
				actual, err := io.ReadAll(body)
				if err != nil || !bytes.Equal(actual, expected) {
					test.Fatalf("body=%x want=%x err=%v", actual, expected, err)
				}
				return integrityResponse(), nil
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(scenario.body))
			request.Header["Content-Encoding"] = slices.Clone(scenario.encodings)
			response := httptest.NewRecorder()
			app.handleInterceptedHTTP(response, request, "origin.invalid")
			if calls != 1 || response.Code != http.StatusOK {
				test.Fatalf("calls=%d status=%d", calls, response.Code)
			}
		})
	}
}

func TestRequestIntegrityPostFailure(test *testing.T) {
	for _, reason := range []string{"reply-lost", "canceled"} {
		test.Run(reason, func(test *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			relayCalls, directCalls := 0, 0
			app := newIntegrityClient(test, func(outgoing *http.Request) (*http.Response, error) {
				defer outgoing.Body.Close()
				if outgoing.URL.Host != "relay.invalid" {
					directCalls++
					return integrityResponse(), nil
				}
				relayCalls++
				if count, err := io.Copy(io.Discard, outgoing.Body); err != nil || count != outgoing.ContentLength {
					test.Fatalf("relay read %d/%d bytes: %v", count, outgoing.ContentLength, err)
				}
				if trace := httptrace.ContextClientTrace(outgoing.Context()); trace != nil && trace.WroteRequest != nil {
					trace.WroteRequest(httptrace.WroteRequestInfo{})
				}
				if reason == "canceled" {
					cancel()
					return nil, context.Canceled
				}
				return nil, io.ErrUnexpectedEOF
			})
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hello"}`))
			response := httptest.NewRecorder()
			app.handleInterceptedHTTP(response, request, "origin.invalid")
			if relayCalls != 1 || directCalls != 0 || app.failOpenReqs.Load() != 0 {
				test.Errorf("submitted POST must not replay: relay=%d direct=%d fail-open=%d", relayCalls, directCalls, app.failOpenReqs.Load())
			}
			if reason == "canceled" && app.defaultRelay.circuitUntil.Load() != 0 {
				test.Error("caller cancellation tripped the relay circuit breaker")
			}
			if reason == "reply-lost" && response.Code != http.StatusBadGateway {
				test.Errorf("ambiguous POST status=%d, want 502", response.Code)
			}
		})
	}
}

type integrityUpload struct{ io.Reader }

func (upload *integrityUpload) Close() error {
	upload.Reader = http.NoBody
	return nil
}

func TestRequestIntegritySizeLimit(test *testing.T) {
	const limit = 64 << 20
	for _, scenario := range []struct {
		name  string
		tail  string
		known bool
	}{
		{"known-over", "!", true},
		{"unknown-over", "!remaining-stream", false},
		{"exact-limit", "", true},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			if testing.Short() && scenario.name != "known-over" {
				test.Skip("requires buffering the full 64 MiB relay limit")
			}
			block := strings.Repeat("0123456789abcdef", 4096)
			var parts []io.Reader
			for range limit / len(block) {
				parts = append(parts, strings.NewReader(block))
			}
			parts = append(parts, strings.NewReader(scenario.tail))
			size := int64(limit + len(scenario.tail))
			source := &io.LimitedReader{R: io.MultiReader(parts...), N: size}
			inputHash := sha256.New()
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", &integrityUpload{io.TeeReader(source, inputHash)})
			declared := int64(-1)
			if scenario.known {
				declared = size
			} else {
				request.TransferEncoding = []string{"chunked"}
			}
			request.ContentLength = declared
			calls := 0
			app := newIntegrityClient(test, func(outgoing *http.Request) (*http.Response, error) {
				calls++
				defer outgoing.Body.Close()
				body := outgoing.Body
				if size == limit {
					if outgoing.URL.Host != "relay.invalid" {
						test.Fatalf("exact-limit body bypassed relay: %s", outgoing.URL)
					}
					body = integrityRelayBody(test, outgoing)
					defer body.Close()
				} else {
					if outgoing.URL.Host != "origin.invalid" || outgoing.ContentLength != declared {
						test.Fatalf("expected direct streaming with original length %d, got host=%s length=%d", declared, outgoing.URL.Host, outgoing.ContentLength)
					}
					if buffered := size - source.N; buffered > limit+1 || (scenario.known && buffered != 0) {
						test.Fatalf("read %d bytes before direct transport started", buffered)
					}
				}
				outputHash := sha256.New()
				count, err := io.Copy(outputHash, body)
				if err != nil || count != size || source.N != 0 || !bytes.Equal(inputHash.Sum(nil), outputHash.Sum(nil)) {
					test.Fatalf("body changed: forwarded=%d size=%d unread=%d err=%v", count, size, source.N, err)
				}
				return integrityResponse(), nil
			})
			response := httptest.NewRecorder()
			app.handleInterceptedHTTP(response, request, "origin.invalid")
			if calls != 1 || response.Code != http.StatusOK {
				test.Fatalf("calls=%d status=%d", calls, response.Code)
			}
		})
	}
}
