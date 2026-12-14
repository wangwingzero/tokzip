package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/netdetect"
)

func TestExplicitBadConfigDoesNotGenerateDefaultCA(test *testing.T) {
	if os.Getenv("TOKZIP_CONFIG_TEST") == "1" {
		os.Args = []string{"tokzip-client", "-gen-ca", "-config", os.Getenv("TOKZIP_CONFIG_FILE")}
		main()
		return
	}
	for _, name := range []string{"missing", "broken"} {
		test.Run(name, func(test *testing.T) {
			dir := test.TempDir()
			config := filepath.Join(dir, name+".json")
			if name == "broken" {
				if err := os.WriteFile(config, []byte("{"), 0600); err != nil {
					test.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestExplicitBadConfigDoesNotGenerateDefaultCA$")
			cmd.Env = append(os.Environ(), "LOCALAPPDATA="+dir, "TOKZIP_CONFIG_TEST=1", "TOKZIP_CONFIG_FILE="+config)
			output, err := cmd.CombinedOutput()
			if err == nil || !bytes.Contains(output, []byte("config")) {
				test.Fatalf("bad config not rejected: %s (%v)", output, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "tokzip", "certs")); !os.IsNotExist(err) {
				test.Fatalf("unexpected default CA directory: %v", err)
			}
		})
	}
}

type failedStream struct{}

func (failedStream) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestBrokenStreamsAreNotSuccessful(test *testing.T) {
	var encoded bytes.Buffer
	compressor := gzip.NewWriter(&encoded)
	_, _ = io.WriteString(compressor, "data: partial\n\n")
	if err := compressor.Close(); err != nil {
		test.Fatal(err)
	}
	for _, kind := range []string{"bad-header", "missing-footer", "relay-read", "direct-read"} {
		test.Run(kind, func(test *testing.T) {
			dir := test.TempDir()
			override := filepath.Join(dir, "mode.override")
			if err := os.WriteFile(override, []byte("metered"), 0600); err != nil {
				test.Fatal(err)
			}
			app := NewClientApp(Config{OverridePath: override, RelayURL: "https://example.test/v1/relay", UpstreamSOCKS5: "direct"}, nil)
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var reader io.Reader = io.MultiReader(strings.NewReader("data: partial\n\n"), failedStream{})
				headers := http.Header{"Content-Type": {"text/event-stream"}}
				switch kind {
				case "bad-header":
					reader = strings.NewReader("not a gzip stream")
					headers.Set("X-Relay-Encoding", "gzip")
				case "missing-footer":
					reader = bytes.NewReader(encoded.Bytes()[:encoded.Len()-8])
					headers.Set("X-Relay-Encoding", "gzip")
				}
				return &http.Response{StatusCode: 200, Header: headers, Body: io.NopCloser(reader), ContentLength: -1}, nil
			})
			app.directClient.Transport = transport
			app.defaultRelay.fastClient.Transport = transport
			if kind == "direct-read" {
				app.defaultRelay.circuitUntil.Store(time.Now().Add(time.Minute).UnixNano())
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				app.handleInterceptedHTTP(writer, req, "example.test")
			}))
			defer server.Close()
			response, err := server.Client().Post(server.URL, "application/json", strings.NewReader("{}"))
			if err != nil {
				test.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if kind == "bad-header" {
				if response.StatusCode != 502 {
					test.Errorf("bad header returned HTTP %d", response.StatusCode)
				}
			} else if err == nil || !bytes.Contains(body, []byte("partial")) {
				test.Errorf("truncated stream %q ended with %v", body, err)
			}
			if app.accelReqs.Load() != 0 {
				test.Error("failed response counted as accelerated")
			}
		})
	}
}

func TestDirectAndRelayPreserveRedirects(test *testing.T) {
	app := NewClientApp(Config{OverridePath: filepath.Join(test.TempDir(), "unused"), UpstreamSOCKS5: "direct", RelayURL: "https://example.test/v1/relay"}, nil)
	for _, client := range []*http.Client{app.directClient, app.defaultRelay.fastClient, app.defaultRelay.bulkClient} {
		calls := 0
		client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls > 1 {
				return nil, errors.New("followed redirect")
			}
			return &http.Response{StatusCode: 307, Body: http.NoBody, Header: http.Header{"Location": {"/different"}}}, nil
		})
		req, _ := http.NewRequestWithContext(context.Background(), "POST", "https://example.test/original", strings.NewReader("{}"))
		response, err := client.Do(req)
		if err != nil || calls != 1 || response.StatusCode != 307 {
			test.Errorf("redirect changed: calls=%d, err=%v", calls, err)
		}
	}
}

func TestModeReturnsActualRoute(test *testing.T) {
	override := filepath.Join(test.TempDir(), "test.override")
	if err := os.WriteFile(override, []byte("metered"), 0600); err != nil {
		test.Fatal(err)
	}
	app := NewClientApp(Config{OverridePath: override}, nil)
	response := httptest.NewRecorder()
	app.handleMode(response, httptest.NewRequest(http.MethodGet, "/mode", nil))
	if !strings.Contains(response.Body.String(), `"effective_mode":"`+string(netdetect.ModeBypass)+`"`) {
		test.Fatalf("no relay: %s", response.Body.String())
	}
}

type duplexResponse struct {
	*httptest.ResponseRecorder
	duplex bool
}

func (writer *duplexResponse) EnableFullDuplex() error {
	writer.duplex = true
	return nil
}

func TestDirectFailureAfterBypassCountsBothUploads(test *testing.T) {
	var sent int
	writer := &duplexResponse{ResponseRecorder: httptest.NewRecorder()}
	app := newHealApp(test, func(lane string, frame []byte) *http.Response {
		sent += len(frame)
		reply := httptest.NewRecorder()
		reply.Header().Set("X-TokZip-Bypass", "1")
		reply.Header().Set("X-TokZip-Frame", "echo")
		reply.WriteHeader(413)
		return reply.Result()
	}, func(request *http.Request) (*http.Response, error) {
		defer request.Body.Close()
		if !writer.duplex {
			test.Error("full duplex not enabled before sending request")
		}
		count, err := io.Copy(io.Discard, request.Body)
		if err != nil {
			test.Fatal(err)
		}
		sent += int(count)
		return nil, io.ErrUnexpectedEOF
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
	app.handleInterceptedHTTP(writer, request, "origin.test")
	if writer.Code != 502 || app.totalWireBytes.Load() != int64(sent) || len(app.history) != 1 || app.history[0].Error == "" {
		test.Errorf("status=%d sent=%d recorded=%d history=%+v", writer.Code, sent, app.totalWireBytes.Load(), app.history)
	}
}
