package socks5

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

type dialResult struct {
	conn net.Conn
	err  error
}

func startDial(test *testing.T, ctx context.Context) (net.Conn, <-chan dialResult) {
	test.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()
	guard := time.Now().Add(5 * time.Second)
	if err := listener.SetDeadline(guard); err != nil {
		test.Fatal(err)
	}
	results := make(chan dialResult, 1)
	go func() {
		conn, err := Dial(ctx, listener.Addr().String(), "127.0.0.1:443")
		results <- dialResult{conn, err}
	}()
	peer, err := listener.Accept()
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { _ = peer.Close() })
	if err := peer.SetDeadline(guard); err != nil {
		test.Fatal(err)
	}
	if _, err := io.ReadFull(peer, make([]byte, 3)); err != nil {
		test.Fatal(err)
	}
	return peer, results
}

func readConnect(test *testing.T, peer net.Conn) {
	test.Helper()
	if _, err := peer.Write([]byte{5, 0}); err != nil {
		test.Fatal(err)
	}
	if _, err := io.ReadFull(peer, make([]byte, 10)); err != nil {
		test.Fatal(err)
	}
}

func awaitDial(test *testing.T, results <-chan dialResult) dialResult {
	test.Helper()
	select {
	case result := <-results:
		if result.conn != nil {
			test.Cleanup(func() { _ = result.conn.Close() })
		}
		return result
	case <-time.After(2 * time.Second):
		test.Fatal("Dial did not return during handshake")
		return dialResult{}
	}
}

func TestDialCancellationDuringHandshake(test *testing.T) {
	for _, stage := range []string{"greeting", "connect"} {
		test.Run(stage, func(test *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			peer, results := startDial(test, ctx)
			if stage == "connect" {
				readConnect(test, peer)
			}
			cancel()
			result := awaitDial(test, results)
			if result.conn != nil || !errors.Is(result.err, context.Canceled) {
				test.Fatalf("expected canceled dial, got %+v", result)
			}
		})
	}
}

func TestDialHandshakeDeadline(test *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, results := startDial(test, ctx)
	result := awaitDial(test, results)
	if result.conn != nil || !errors.Is(result.err, context.DeadlineExceeded) {
		test.Fatalf("expected deadline exceeded, got %v", result.err)
	}
}

func TestDialSuccessOutlivesDeadline(test *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	peer, results := startDial(test, ctx)
	readConnect(test, peer)
	if _, err := peer.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 1}); err != nil {
		test.Fatal(err)
	}
	result := awaitDial(test, results)
	if result.err != nil {
		test.Fatal(result.err)
	}
	<-ctx.Done()
	if _, err := result.conn.Write([]byte("request")); err != nil {
		test.Fatal(err)
	}
	if _, err := peer.Write([]byte("ok")); err != nil {
		test.Fatal(err)
	}
	response := make([]byte, 2)
	if _, err := io.ReadFull(result.conn, response); err != nil || string(response) != "ok" {
		test.Fatalf("read after deadline: response=%q, err=%v", response, err)
	}
}

func TestPeekClientHelloBytesPreservesNonTLSOnce(test *testing.T) {
	input := []byte("plain protocol data")
	reader := bufio.NewReader(bytes.NewReader(input))
	prefix, err := PeekClientHelloBytes(reader)
	if err != nil {
		test.Fatal(err)
	}
	got, err := io.ReadAll(io.MultiReader(bytes.NewReader(prefix), reader))
	if err != nil || !bytes.Equal(got, input) {
		test.Fatalf("replayed data = %q, err=%v; want %q", got, err, input)
	}
}
