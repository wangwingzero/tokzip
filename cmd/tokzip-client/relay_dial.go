package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/wangwingzero/tokzip/internal/socks5"
)

func relayNetworkFailure(err error) bool {
	var networkError *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &networkError) && (networkError.Op == "dial" || networkError.Op == "read" || networkError.Op == "write"))
}

func (relay *relayRuntime) directThenSOCKS5(transport *http.Transport, upstream string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		pinned := transport.TLSClientConfig.Clone()
		dialer := tls.Dialer{
			NetDialer: &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second},
			Config:    pinned,
		}
		primary, cancel := context.WithTimeout(ctx, 4*time.Second)
		conn, err := dialer.DialContext(primary, network, address)
		cancel()
		if err == nil {
			relay.viaFallback.Store(false)
			return conn, nil
		}
		if ctx.Err() != nil || !relayNetworkFailure(err) {
			return nil, err
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		backup, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		tunnel, err := socks5.Dial(backup, upstream, address)
		if err != nil {
			return nil, err
		}
		config := pinned.Clone()
		config.ServerName = host
		secured := tls.Client(tunnel, config)
		if err := secured.HandshakeContext(backup); err != nil {
			_ = tunnel.Close()
			return nil, err
		}
		relay.viaFallback.Store(true)
		return secured, nil
	}
}
