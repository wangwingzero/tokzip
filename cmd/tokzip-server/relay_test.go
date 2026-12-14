package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/protocol"
)

func localRelay(test *testing.T, origin http.HandlerFunc, configure ...func(*Server)) (*Server, *httptest.Server) {
	test.Helper()
	upstream := httptest.NewServer(origin)
	test.Cleanup(upstream.Close)
	transport := newUpstreamTransport("")
	test.Cleanup(transport.CloseIdleConnections)
	server := NewRelayServerWithLimits(test.Name(), 8<<20, time.Hour, 16, 1, transport, upstream.URL)
	for _, setup := range configure {
		setup(server)
	}
	relay := httptest.NewServer(http.HandlerFunc(server.handleRelay))
	relay.Client().Timeout = 5 * time.Second
	test.Cleanup(relay.Close)
	return server, relay
}

func relayRequest(test *testing.T, method string, payload []byte, compress bool) *http.Request {
	test.Helper()
	meta := protocol.RelayMeta{Method: method, Target: "https://api.openai.com/v1/test"}
	prepared, err := protocol.PreparePayload(meta, payload, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	frame, _, _, err := protocol.EncodeFrameV2(prepared, protocol.EncodeOptions{})
	if err != nil {
		test.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, "/v1/relay", bytes.NewReader(frame))
	if err != nil {
		test.Fatal(err)
	}
	request.Header.Set("X-Relay-Auth", test.Name())
	if compress {
		request.Header.Set("X-Relay-Accept-Encoding", "gzip")
	}
	return request
}

func postRelayFrame(test *testing.T, relay *httptest.Server, request *http.Request) *http.Response {
	test.Helper()
	outbound, err := http.NewRequest(http.MethodPost, relay.URL+"/v1/relay", request.Body)
	if err != nil {
		test.Fatal(err)
	}
	outbound.Header = request.Header
	outbound.ContentLength = request.ContentLength
	response, err := relay.Client().Do(outbound)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { response.Body.Close() })
	return response
}

type uploadInspector struct{}

func (uploadInspector) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	if _, err := io.Copy(io.Discard, request.Body); err != nil {
		return nil, err
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: request}
	if request.GetBody != nil {
		response.Header.Set("X-Test-Replayable", "1")
	}
	return response, nil
}

func TestRelayDoesNotRetainUploadForReplay(test *testing.T) {
	_, relay := localRelay(test, http.NotFound, func(server *Server) {
		server.upstreamTr.RegisterProtocol("http", uploadInspector{})
	})
	response := postRelayFrame(test, relay, relayRequest(test, http.MethodPost, []byte("{}"), false))
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Test-Replayable") != "" {
		test.Fatalf("unexpected replayable upload: status = %d, headers = %v", response.StatusCode, response.Header)
	}
}

func TestRelayUploadReaderConcurrentClose(test *testing.T) {
	marker := []byte(protocol.BlobMarkerHead + strings.Repeat("0", 64))
	body, _ := protocol.BuildReconstructedBody([][]byte{marker}, func([32]byte) ([]byte, bool) { return make([]byte, 128<<10), true })
	reader := body.NewReader()
	if _, err := reader.Read(make([]byte, 1)); err != nil {
		test.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- reader.Close() }()
	reader.Read(make([]byte, 512))
	if err := <-closed; err != nil {
		test.Fatal(err)
	}
	if count, err := reader.Read(make([]byte, 1)); count != 0 || err != io.EOF {
		test.Fatalf("closed reader returned %d bytes, err = %v", count, err)
	}
}

func TestRelaySSECompletion(test *testing.T) {
	const event = "data: first\n\n"
	for _, scenario := range []struct {
		name     string
		compress bool
		truncate bool
	}{
		{name: "plain"},
		{name: "gzip", compress: true},
		{name: "plain-interrupted", truncate: true},
		{name: "gzip-interrupted", compress: true, truncate: true},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			_, relay := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(writer, event)
				writer.(http.Flusher).Flush()
				if scenario.truncate {
					panic(http.ErrAbortHandler)
				}
			})
			response := postRelayFrame(test, relay, relayRequest(test, http.MethodPost, []byte("{}"), scenario.compress))
			if response.StatusCode != http.StatusOK {
				test.Fatalf("status = %d", response.StatusCode)
			}
			var source io.Reader = response.Body
			if scenario.compress {
				if response.Header.Get("X-Relay-Encoding") != "gzip" {
					test.Fatal("missing relay gzip marker")
				}
				decoder, err := gzip.NewReader(response.Body)
				if err != nil {
					test.Fatal(err)
				}
				defer decoder.Close()
				source = decoder
			}
			body, err := io.ReadAll(source)
			if string(body) != event || (err != nil) != scenario.truncate {
				test.Fatalf("body = %q, err = %v, want interrupted = %t", body, err, scenario.truncate)
			}
		})
	}
}

func TestRelayGzipHeaderPrecedesFirstEvent(test *testing.T) {
	const event = "data: first\n\n"
	release := make(chan struct{}, 1)
	defer close(release)
	_, relay := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		writer.(http.Flusher).Flush()
		select {
		case <-release:
			io.WriteString(writer, event)
		case <-request.Context().Done():
		}
	})
	response := postRelayFrame(test, relay, relayRequest(test, http.MethodPost, nil, true))
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Relay-Encoding") != "gzip" {
		test.Fatalf("unexpected initial response: %d %v", response.StatusCode, response.Header)
	}
	decoder, err := gzip.NewReader(response.Body)
	if err != nil {
		test.Fatalf("gzip header unavailable before first event: %v", err)
	}
	defer decoder.Close()
	release <- struct{}{}
	body, err := io.ReadAll(decoder)
	if err != nil || string(body) != event {
		test.Fatalf("first event = %q, err = %v", body, err)
	}
}

func TestRelayNoBodyCompression(test *testing.T) {
	for _, scenario := range []struct {
		method string
		status int
	}{
		{http.MethodHead, http.StatusOK},
		{http.MethodPost, http.StatusNoContent},
		{http.MethodPost, http.StatusResetContent},
		{http.MethodGet, http.StatusNotModified},
	} {
		test.Run(http.StatusText(scenario.status), func(test *testing.T) {
			_, relay := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				if request.Method == http.MethodHead {
					writer.Header().Set("Content-Length", "143")
				}
				writer.WriteHeader(scenario.status)
			})
			response := postRelayFrame(test, relay, relayRequest(test, scenario.method, nil, true))
			body, err := io.ReadAll(response.Body)
			if response.StatusCode != scenario.status || response.Header.Get("X-Relay-Encoding") != "" || err != nil || len(body) != 0 {
				test.Fatalf("status = %d, header = %v, body bytes = %d, err = %v", response.StatusCode, response.Header, len(body), err)
			}
		})
	}
}

func TestRelayOriginCannotSignalBypass(test *testing.T) {
	_, relay := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-TokZip-Bypass", "1")
		writer.Header().Set("X-TokZip-Frame", "upstream")
		writer.WriteHeader(http.StatusRequestEntityTooLarge)
		io.WriteString(writer, "upstream limit")
	})
	response := postRelayFrame(test, relay, relayRequest(test, http.MethodPost, []byte("{}"), false))
	body, err := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusRequestEntityTooLarge || response.Header.Get("X-TokZip-Bypass") != "" || response.Header.Get("X-TokZip-Frame") != "" || err != nil || string(body) != "upstream limit" {
		test.Fatalf("origin 413 status = %d, header = %v, body = %q, err = %v", response.StatusCode, response.Header, body, err)
	}
}

func relayHealth(test *testing.T, server *Server) map[string]any {
	test.Helper()
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	request.Header.Set("X-Relay-Auth", test.Name())
	result := httptest.NewRecorder()
	server.handleHealthz(result, request)
	var health map[string]any
	if err := json.Unmarshal(result.Body.Bytes(), &health); err != nil {
		test.Fatal(err)
	}
	return health
}

func TestRelayDefaultHealthAndHeaderTimeout(test *testing.T) {
	server, _ := localRelay(test, http.NotFound)
	health := relayHealth(test, server)
	if health["cache_capacity_bytes"] != float64(8<<20) || health["max_inner_bytes"] != float64(128<<20) || health["downlink_gzip"] != true {
		test.Errorf("unexpected default budget: %v", health)
	}
	if server.upstreamTr.ResponseHeaderTimeout != 180*time.Second {
		test.Errorf("upstream response header timeout = %s", server.upstreamTr.ResponseHeaderTimeout)
	}
}

type rejectedRelayWriter struct{ *httptest.ResponseRecorder }

func (writer rejectedRelayWriter) Write(data []byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestRelayGzipWriteFailureAborts(test *testing.T) {
	for _, body := range []string{"", "body"} {
		test.Run("payload-"+body, func(test *testing.T) {
			server, _ := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				io.WriteString(writer, body)
			})
			defer func() {
				if failure := recover(); failure != http.ErrAbortHandler {
					test.Fatalf("expected stream abort; got %v", failure)
				}
			}()
			server.handleRelay(rejectedRelayWriter{httptest.NewRecorder()}, relayRequest(test, http.MethodPost, nil, true))
		})
	}
}

type zeroStream struct{}

func (zeroStream) Read(buffer []byte) (int, error) {
	clear(buffer)
	return len(buffer), nil
}

func TestRelayWireLimitBeforeUpstream(test *testing.T) {
	var hits atomic.Int32
	server, _ := localRelay(test, func(writer http.ResponseWriter, request *http.Request) { hits.Add(1) })
	for _, unknown := range []bool{false, true} {
		request := relayRequest(test, http.MethodPost, []byte("{}"), false)
		request.Header.Set("X-TokZip-Frame", "test-attempt")
		request.Body = io.NopCloser(io.MultiReader(request.Body, io.LimitReader(zeroStream{}, 64<<20)))
		request.ContentLength += 64 << 20
		if unknown {
			request.ContentLength = -1
		}
		result := httptest.NewRecorder()
		server.handleRelay(result, request)
		if result.Code != http.StatusRequestEntityTooLarge || result.Header().Get("X-TokZip-Bypass") != "1" || result.Header().Get("X-TokZip-Frame") != "test-attempt" || hits.Load() != 0 {
			test.Errorf("unknown = %t, status = %d, header = %v, upstream hits = %d", unknown, result.Code, result.Header(), hits.Load())
		}
	}
}

func TestRelayMicroBudget(test *testing.T) {
	flags := flag.NewFlagSet("limits", flag.ContinueOnError)
	limits := bindRelayLimits(flags)
	if err := flags.Parse([]string{"-max-inner-mb=8", "-no-downlink-gzip", "-response-header-timeout=2s"}); err != nil {
		test.Fatal(err)
	}
	if err := limits.validate(); err != nil {
		test.Fatal(err)
	}
	var hits atomic.Int32
	server, relay := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
		hits.Add(1)
		if encoding := request.Header.Get("Accept-Encoding"); encoding != "" {
			test.Errorf("implicit upstream encoding with downlink compression off: %q", encoding)
		}
		writer.Header().Set("Content-Type", "application/json")
		io.WriteString(writer, "{}")
	}, func(server *Server) {
		server.applyRelayLimits(*limits)
	})
	health := relayHealth(test, server)
	if health["max_inner_bytes"] != float64(8<<20) || health["downlink_gzip"] != false || server.upstreamTr.ResponseHeaderTimeout != 2*time.Second {
		test.Fatalf("effective micro settings: %v; timeout = %s", health, server.upstreamTr.ResponseHeaderTimeout)
	}
	payload := make([]byte, 9<<20)
	if _, err := rand.Read(payload); err != nil {
		test.Fatal(err)
	}
	request := relayRequest(test, http.MethodPost, payload, true)
	for _, unknown := range []bool{false, true} {
		if unknown {
			body, err := request.GetBody()
			if err != nil {
				test.Fatal(err)
			}
			request.Body = body
			request.ContentLength = -1
		}
		response := postRelayFrame(test, relay, request)
		_, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusRequestEntityTooLarge || response.Header.Get("X-TokZip-Bypass") != "1" || hits.Load() != 0 {
			test.Fatalf("status = %d, header = %v, err = %v, upstream hits = %d", response.StatusCode, response.Header, err, hits.Load())
		}
	}
	response := postRelayFrame(test, relay, relayRequest(test, http.MethodPost, []byte("{}"), true))
	body, err := io.ReadAll(response.Body)
	if err != nil || response.Header.Get("X-Relay-Encoding") != "" || string(body) != "{}" || hits.Load() != 1 {
		test.Fatalf("subsequent response header = %v, body = %q, err = %v, upstream hits = %d", response.Header, body, err, hits.Load())
	}
}

func TestRelayInvalidLimits(test *testing.T) {
	for _, argument := range []string{"-max-inner-mb=0", "-max-inner-mb=129", "-response-header-timeout=0", "-response-header-timeout=-1s"} {
		flags := flag.NewFlagSet("limits", flag.ContinueOnError)
		limits := bindRelayLimits(flags)
		if err := flags.Parse([]string{argument}); err != nil {
			test.Fatal(err)
		}
		if limits.validate() == nil {
			test.Errorf("accepted %q", argument)
		}
	}
}

func TestRelayHeaderTimeoutReleasesSlot(test *testing.T) {
	var hits atomic.Int32
	_, relay := localRelay(test, func(writer http.ResponseWriter, request *http.Request) {
		io.Copy(io.Discard, request.Body)
		if hits.Add(1) == 1 {
			<-request.Context().Done()
			return
		}
		writer.WriteHeader(http.StatusOK)
	}, func(server *Server) {
		server.applyRelayLimits(relayLimits{maxInnerMB: 24, responseHeaderTimeout: 150 * time.Millisecond})
	})
	for _, expected := range []int{http.StatusBadGateway, http.StatusOK} {
		response := postRelayFrame(test, relay, relayRequest(test, http.MethodPost, []byte("{}"), false))
		if response.StatusCode != expected || response.Header.Get("X-TokZip-Bypass") != "" {
			test.Fatalf("expected %d, got %d; headers = %v", expected, response.StatusCode, response.Header)
		}
	}
}

func TestRelayShutdownDrains(test *testing.T) {
	for _, scenario := range []struct {
		name  string
		grace time.Duration
	}{
		{"complete", 3 * time.Second},
		{"timeout", 150 * time.Millisecond},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				test.Fatal(err)
			}
			started := make(chan struct{})
			release := make(chan struct{})
			draining := make(chan struct{})
			server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				close(started)
				select {
				case <-release:
					io.WriteString(writer, "done")
				case <-request.Context().Done():
				}
			})}
			defer server.Close()
			server.RegisterOnShutdown(func() { close(draining) })
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			finished := make(chan error, 1)
			go func() { finished <- serveAndDrain(ctx, server, listener, scenario.grace) }()
			clientDone := make(chan string, 1)
			go func() {
				client := &http.Client{Timeout: 4 * time.Second}
				response, err := client.Get("http://" + listener.Addr().String())
				if err != nil {
					clientDone <- err.Error()
					return
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				clientDone <- string(body)
			}()
			select {
			case <-started:
			case <-time.After(4 * time.Second):
				test.Fatal("handler did not start")
			}
			stop()
			select {
			case <-draining:
			case <-time.After(4 * time.Second):
				test.Fatal("shutdown did not start")
			}
			if scenario.name == "complete" {
				select {
				case err := <-finished:
					test.Fatalf("returned before draining: %v", err)
				case <-time.After(25 * time.Millisecond):
				}
				close(release)
			}
			select {
			case err := <-finished:
				if scenario.name == "timeout" && !errors.Is(err, context.DeadlineExceeded) || scenario.name == "complete" && err != nil {
					test.Fatalf("shutdown returned %v", err)
				}
			case <-time.After(4 * time.Second):
				test.Fatal("shutdown did not finish")
			}
			if result := <-clientDone; scenario.name == "complete" && result != "done" {
				test.Fatalf("in-flight request = %s", result)
			}
		})
	}
}
