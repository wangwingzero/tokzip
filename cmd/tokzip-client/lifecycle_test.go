package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/certs"
)

const lifecycleHost = "api.lifecycle.test"

func startLifecycleClient(test *testing.T, config Config) (*net.TCPConn, *tls.Config, func()) {
	test.Helper()
	dir := test.TempDir()
	ca, certPath, err := certs.GenerateAndSaveCA(dir, []string{lifecycleHost}, true)
	if err != nil {
		test.Fatal(err)
	}
	config.OverridePath = filepath.Join(dir, "mode.override")
	if err := os.WriteFile(config.OverridePath, []byte("satellite\n"), 0o600); err != nil {
		test.Fatal(err)
	}
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	config.ListenAddr = reservation.Addr().String()
	config.AdminAddr = "127.0.0.1:0"
	app := NewClientApp(config, ca)
	if err := reservation.Close(); err != nil {
		test.Fatal(err)
	}
	ctx, cancel := context.WithCancel(test.Context())
	test.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	stop := func() {
		test.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				test.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			test.Fatal("ClientApp.Run did not return after cancellation")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", config.ListenAddr, 100*time.Millisecond)
		if err == nil {
			test.Cleanup(func() { _ = conn.Close() })
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				test.Fatal(err)
			}
			return conn.(*net.TCPConn), &tls.Config{RootCAs: caCertPool(test, certPath), ServerName: lifecycleHost}, stop
		}
		if time.Now().After(deadline) {
			test.Fatalf("dial client: %v", err)
		}
		select {
		case err := <-done:
			test.Fatalf("client exited during startup: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestClientRunCancelsIncompleteHandshake(test *testing.T) {
	conn, _, stop := startLifecycleClient(test, Config{UpstreamSOCKS5: "direct"})
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		test.Fatal(err)
	}
	var method [2]byte
	if _, err := io.ReadFull(conn, method[:]); err != nil || method != [2]byte{5, 0} {
		test.Fatalf("SOCKS greeting: %v, %v", method, err)
	}
	stop()
}

func openLifecycleTunnel(test *testing.T, conn net.Conn, target string) {
	test.Helper()
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		test.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		test.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		test.Fatalf("CONNECT failed: %s", response.Status)
	}
}

func TestClientRunExitsAfterHTTPKeepAliveCloses(test *testing.T) {
	relay := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "accepted")
	}))
	defer relay.Close()
	upstream, _ := startMockSOCKS5(test, "")
	conn, tlsConfig, stop := startLifecycleClient(test, Config{
		UpstreamSOCKS5:  upstream,
		RelayURL:        relay.URL + "/v1/relay",
		RelayPSK:        newTestPSK(test),
		RelayCertSHA256: fmt.Sprintf("%x", sha256.Sum256(relay.Certificate().Raw)),
		DirectRelay:     true,
	})
	openLifecycleTunnel(test, conn, lifecycleHost+":443")
	client := tls.Client(conn, tlsConfig)
	reader := bufio.NewReader(client)
	for range 2 {
		if _, err := fmt.Fprintf(client, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", lifecycleHost); err != nil {
			test.Fatal(err)
		}
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			test.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || string(body) != "accepted" {
			test.Fatalf("keep-alive response: %s %q, %v", response.Status, body, err)
		}
	}
	if err := client.Close(); err != nil {
		test.Fatal(err)
	}
	stop()
}

func TestClientPassthroughPreservesReplyAfterCloseWrite(test *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()
	conn, _, stop := startLifecycleClient(test, Config{UpstreamSOCKS5: "direct"})
	openLifecycleTunnel(test, conn, listener.Addr().String())
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		test.Fatal(err)
	}
	upstream, err := listener.AcceptTCP()
	if err != nil {
		test.Fatal(err)
	}
	defer upstream.Close()
	if err := upstream.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		test.Fatal(err)
	}
	if _, err := io.WriteString(conn, "request"); err != nil {
		test.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		test.Fatal(err)
	}
	request, err := io.ReadAll(upstream)
	if err != nil || string(request) != "request" {
		test.Fatalf("upstream request before EOF: %q, %v", request, err)
	}
	want := bytes.Repeat([]byte("response"), 8192)
	if _, err := upstream.Write(want); err != nil {
		test.Fatal(err)
	}
	if err := upstream.CloseWrite(); err != nil {
		test.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(got, want) {
		test.Fatalf("response after CloseWrite: got %d bytes, want %d, %v", len(got), len(want), err)
	}
	stop()
}
