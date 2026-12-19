package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
			for _, client := range app.directClients {
				client.Transport = transport
			}
			for _, client := range app.defaultRelay.fastClients {
				client.Transport = transport
			}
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
	clients := append(append([]*http.Client{}, app.directClients...), app.defaultRelay.fastClients...)
	clients = append(clients, app.defaultRelay.bulkClients...)
	for _, client := range clients {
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

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startTestProxyServer(t *testing.T, app *ClientApp) (string, *syncBuffer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			app.handleInterceptedHTTP(w, r, "origin.test")
		}),
		ErrorLog: log.New(logs, "", 0),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), logs
}

func TestDirectEarlyPathsUnreadBodyKeepAliveNoPanic(t *testing.T) {
	for _, tc := range []struct {
		name       string
		override   string
		encoding   string
		transport  func(*http.Request) (*http.Response, error)
		wantStatus int
	}{
		{
			name:       "bypass-upstream-error",
			override:   "bypass",
			transport:  func(req *http.Request) (*http.Response, error) { return nil, errors.New("dial failed") },
			wantStatus: http.StatusBadGateway,
		},
		{
			name:     "bypass-upstream-early-401",
			override: "bypass",
			transport: func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 401, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("unauthorized"))}, nil
			},
			wantStatus: 401,
		},
		{
			name:       "unsupported-encoding-upstream-error",
			override:   "metered",
			encoding:   "br",
			transport:  func(req *http.Request) (*http.Response, error) { return nil, errors.New("dial failed") },
			wantStatus: http.StatusBadGateway,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			override := filepath.Join(t.TempDir(), "mode.override")
			if err := os.WriteFile(override, []byte(tc.override), 0600); err != nil {
				t.Fatal(err)
			}
			app := NewClientApp(Config{OverridePath: override, UpstreamSOCKS5: "direct", RelayURL: "https://example.test/v1/relay"}, nil)
			for _, client := range app.directClients {
				client.Transport = roundTripFunc(tc.transport)
			}
			addr, logs := startTestProxyServer(t, app)
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: false, MaxIdleConnsPerHost: 1}}
			defer client.CloseIdleConnections()
			payload := bytes.Repeat([]byte("x"), 4096)
			for i := 0; i < 5; i++ {
				req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/messages", bytes.NewReader(payload))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				if tc.encoding != "" {
					req.Header.Set("Content-Encoding", tc.encoding)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("request %d failed: %v (logs=%s)", i+1, err, logs.String())
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("request %d status=%d want=%d", i+1, resp.StatusCode, tc.wantStatus)
				}
			}
			time.Sleep(50 * time.Millisecond)
			if strings.Contains(logs.String(), "invalid concurrent Body.Read call") {
				t.Fatalf("keep-alive server panicked: %s", logs.String())
			}
		})
	}
}

func TestDirectForwardStripsExpectHeader(t *testing.T) {
	override := filepath.Join(t.TempDir(), "mode.override")
	if err := os.WriteFile(override, []byte("bypass"), 0600); err != nil {
		t.Fatal(err)
	}
	app := NewClientApp(Config{OverridePath: override, UpstreamSOCKS5: "direct", RelayURL: "https://example.test/v1/relay"}, nil)
	var gotExpect string
	for _, client := range app.directClients {
		client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotExpect = req.Header.Get("Expect")
			_, _ = io.Copy(io.Discard, req.Body)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
	}
	req := httptest.NewRequest(http.MethodPost, "https://origin.test/v1/messages", strings.NewReader("{}"))
	req.Header.Set("Expect", "100-continue")
	rec := httptest.NewRecorder()
	app.handleInterceptedHTTP(rec, req, "origin.test")
	if rec.Code != 200 || gotExpect != "" {
		t.Fatalf("status=%d expect=%q", rec.Code, gotExpect)
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	unblock chan struct{}
}

func (w *deadlineRecorder) SetReadDeadline(time.Time) error {
	select {
	case <-w.unblock:
	default:
		close(w.unblock)
	}
	return nil
}

func TestStreamBodyGuardAbortUnblocksRead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	guard := newStreamBodyGuard(pr)
	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := guard.Read(buf)
		readDone <- err
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		guard.mu.Lock()
		active := guard.active
		guard.mu.Unlock()
		if active == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	unblock := make(chan struct{})
	writer := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder(), unblock: unblock}
	go func() {
		<-unblock
		_ = pw.CloseWithError(io.ErrClosedPipe)
	}()
	start := time.Now()
	guard.Abort(http.NewResponseController(writer))
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Abort took too long: %v", elapsed)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("expected error from aborted read")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked read did not return after Abort")
	}
	if _, err := guard.Read(make([]byte, 4)); err == nil {
		t.Fatal("expected subsequent read to fail after abort")
	}
}
