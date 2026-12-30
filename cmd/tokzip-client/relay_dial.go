package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/wangwingzero/tokzip/internal/socks5"
)

var (
	relayDirectDialTimeout      = 6 * time.Second
	relayDirectFallbackCooldown = 3 * time.Minute
)

func relayNetworkFailure(err error) bool {
	var networkError *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &networkError) && (networkError.Op == "dial" || networkError.Op == "read" || networkError.Op == "write"))
}

func (relay *relayRuntime) directThenSOCKS5(transport *http.Transport, upstream string) func(context.Context, string, string) (net.Conn, error) {
	return relay.directThenSOCKS5Dynamic(transport, upstream, nil, true)
}

func (relay *relayRuntime) directThenSOCKS5Dynamic(transport *http.Transport, upstream string, shouldDirect func() bool, allowFallback bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		pinned := transport.TLSClientConfig.Clone()
		dialDirect := func(parent context.Context) (net.Conn, error) {
			dialer := tls.Dialer{
				NetDialer: &net.Dialer{Timeout: relayDirectDialTimeout, KeepAlive: 30 * time.Second},
				Config:    pinned,
			}
			primary, cancel := context.WithTimeout(parent, relayDirectDialTimeout)
			defer cancel()
			return dialer.DialContext(primary, network, address)
		}
		dialBackup := func(parent context.Context) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			backup, cancel := context.WithTimeout(parent, 15*time.Second)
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
			return secured, nil
		}

		if shouldDirect != nil && !shouldDirect() {
			conn, err := dialBackup(ctx)
			if err == nil {
				relay.viaFallback.Store(false)
			}
			return conn, err
		}

		if !allowFallback {
			conn, err := dialDirect(ctx)
			if err == nil {
				relay.clearDirectCooldown()
				relay.viaFallback.Store(false)
			}
			return conn, err
		}

		if relay.inDirectCooldown(time.Now()) {
			conn, err := dialBackup(ctx)
			if err == nil {
				relay.viaFallback.Store(true)
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, err
			}
			relay.clearDirectCooldown()
			directConn, directErr := dialDirect(ctx)
			if directErr == nil {
				relay.viaFallback.Store(false)
				return directConn, nil
			}
			return nil, err
		}

		conn, err := dialDirect(ctx)
		if err == nil {
			relay.clearDirectCooldown()
			relay.viaFallback.Store(false)
			return conn, nil
		}
		if ctx.Err() != nil || !relayNetworkFailure(err) {
			return nil, err
		}
		secured, berr := dialBackup(ctx)
		if berr != nil {
			return nil, berr
		}
		wasFallback := relay.viaFallback.Swap(true)
		relay.directCooldownUntil.Store(time.Now().Add(relayDirectFallbackCooldown).UnixNano())
		if !wasFallback {
			log.Printf("[ROUTE] relay=%s direct dial failed (%s); using SOCKS5 fallback for %s",
				relay.profile.Name, sanitizeRelayErr(err, relay.profile.RelayPSK, relay.profile.RelayCertSHA256), relayDirectFallbackCooldown)
		}
		return secured, nil
	}
}
