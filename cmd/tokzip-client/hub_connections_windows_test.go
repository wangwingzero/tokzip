package main

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHubConnectionCountsWindows(test *testing.T) {
	image, err := os.Executable()
	if err != nil {
		test.Fatal(err)
	}
	name := filepath.Base(image)
	listen := func() *net.TCPListener {
		test.Helper()
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			test.Fatal(err)
		}
		test.Cleanup(func() { listener.Close() })
		return listener
	}
	connect := func(listener *net.TCPListener) {
		test.Helper()
		client, err := net.DialTimeout("tcp4", listener.Addr().String(), 3*time.Second)
		if err != nil {
			test.Fatal(err)
		}
		test.Cleanup(func() { client.Close() })
		server, err := listener.AcceptTCP()
		if err != nil {
			test.Fatal(err)
		}
		test.Cleanup(func() { server.Close() })
	}
	proxy, upstream := listen(), listen()
	proxyPort := proxy.Addr().(*net.TCPAddr).Port
	upstreamPort := upstream.Addr().(*net.TCPAddr).Port
	for _, names := range [][]string{nil, {""}, {image}, {name[1:]}, {strings.TrimSuffix(name, ".exe")}, {"*.exe"}} {
		if direct, other := hubConnectionCounts(names, proxyPort, upstreamPort); direct != nil || other != nil {
			test.Fatal("unconfigured or unmatched process names must return unknown counts")
		}
	}
	names := []string{"missing-hub-process.exe", strings.ToUpper(name), name}
	check := func(wantProxy, wantUpstream int) {
		test.Helper()
		gotProxy, gotUpstream := hubConnectionCounts(names, proxyPort, upstreamPort)
		if gotProxy == nil || gotUpstream == nil {
			test.Fatal("local process and connection snapshots should be available")
		}
		if *gotProxy != wantProxy || *gotUpstream != wantUpstream {
			test.Fatalf("got %d/%d established connections, want %d/%d", *gotProxy, *gotUpstream, wantProxy, wantUpstream)
		}
	}
	check(0, 0)
	connect(proxy)
	connect(proxy)
	connect(upstream)
	check(2, 1)
	gotProxy, gotUpstream := hubConnectionCounts([]string{strings.ToUpper(name)}, proxyPort, 0)
	if gotProxy == nil || *gotProxy != 2 || gotUpstream != nil {
		test.Fatal("case-insensitive full name with no configured upstream should return 2/unknown")
	}
}

func TestHubCountTCPRowsWindows(test *testing.T) {
	const proxyPort, upstreamPort = 10828, 10808
	owners := map[uint32]bool{42: true, 43: true}
	table := make([]byte, 4)
	addRow := func(pid, state, remoteIP uint32, port uint16) {
		row := make([]byte, 24)
		binary.LittleEndian.PutUint32(row, state)
		binary.BigEndian.PutUint32(row[12:], remoteIP)
		binary.BigEndian.PutUint16(row[16:], port)
		row[18], row[19] = 0xff, 0xff
		binary.LittleEndian.PutUint32(row[20:], pid)
		table = append(table, row...)
		binary.LittleEndian.PutUint32(table, uint32((len(table)-4)/24))
	}
	addRow(42, 5, 0x7f000001, proxyPort)
	addRow(43, 5, 0x7f000001, proxyPort)
	addRow(43, 5, 0x7f000001, upstreamPort)
	addRow(42, 5, 0x7f000002, proxyPort)
	addRow(42, 5, 0x7f000001, 12345)
	addRow(42, 8, 0x7f000001, upstreamPort)
	addRow(99, 5, 0x7f000001, upstreamPort)
	proxy, upstream := hubCountTCPRows(table, owners, proxyPort, upstreamPort)
	if proxy == nil || upstream == nil || *proxy != 2 || *upstream != 1 {
		test.Fatal("only established connections from selected owners to the exact loopback endpoint should count")
	}
	for _, invalid := range [][]byte{nil, table[:3], table[:len(table)-1], {255, 255, 255, 255}} {
		if proxy, upstream := hubCountTCPRows(invalid, owners, proxyPort, upstreamPort); proxy != nil || upstream != nil {
			test.Fatal("invalid or truncated TCP tables must return unknown counts")
		}
	}
}
