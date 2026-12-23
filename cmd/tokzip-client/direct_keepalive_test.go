package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDirectAndRelayTransportKeepaliveConfig(t *testing.T) {
	dir := t.TempDir()
	override := filepath.Join(dir, "mode.override")
	if err := os.WriteFile(override, []byte("metered"), 0o600); err != nil {
		t.Fatal(err)
	}

	app := NewClientApp(Config{
		OverridePath:   override,
		UpstreamSOCKS5: "direct",
		DirectRelay:    true,
		RelayURL:       "https://relay.example.test/v1/relay",
		RelayPSK:       "keepalive-test-psk",
	}, nil)
	defer app.closeIdleConnections()

	if len(app.directClients) == 0 {
		t.Fatal("expected non-empty directClients pool")
	}
	for i, c := range app.directClients {
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("directClients[%d] transport is %T, want *http.Transport", i, c.Transport)
		}
		if tr.IdleConnTimeout != DirectIdleConnTimeout {
			t.Fatalf("directClients[%d] IdleConnTimeout=%v, want %v", i, tr.IdleConnTimeout, DirectIdleConnTimeout)
		}
		if tr.HTTP2 == nil {
			t.Fatalf("directClients[%d] HTTP2 config is nil", i)
		}
		if tr.HTTP2.SendPingTimeout != DirectHTTP2SendPingTimeout {
			t.Fatalf("directClients[%d] SendPingTimeout=%v, want %v", i, tr.HTTP2.SendPingTimeout, DirectHTTP2SendPingTimeout)
		}
		if tr.HTTP2.PingTimeout != DirectHTTP2PingTimeout {
			t.Fatalf("directClients[%d] PingTimeout=%v, want %v", i, tr.HTTP2.PingTimeout, DirectHTTP2PingTimeout)
		}
	}

	if app.defaultRelay == nil {
		t.Fatal("expected non-nil defaultRelay")
	}
	checkRelayPool := func(name string, clients []*http.Client) {
		t.Helper()
		if len(clients) == 0 {
			t.Fatalf("expected non-empty %s pool", name)
		}
		for i, c := range clients {
			tr, ok := c.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("%s[%d] transport is %T, want *http.Transport", name, i, c.Transport)
			}
			if tr.IdleConnTimeout != RelayIdleConnTimeout {
				t.Fatalf("%s[%d] IdleConnTimeout=%v, want %v", name, i, tr.IdleConnTimeout, RelayIdleConnTimeout)
			}
			if tr.HTTP2 == nil {
				t.Fatalf("%s[%d] HTTP2 config is nil", name, i)
			}
			if tr.HTTP2.SendPingTimeout != RelayHTTP2SendPingTimeout {
				t.Fatalf("%s[%d] SendPingTimeout=%v, want %v", name, i, tr.HTTP2.SendPingTimeout, RelayHTTP2SendPingTimeout)
			}
			if tr.HTTP2.PingTimeout != RelayHTTP2PingTimeout {
				t.Fatalf("%s[%d] PingTimeout=%v, want %v", name, i, tr.HTTP2.PingTimeout, RelayHTTP2PingTimeout)
			}
		}
	}
	checkRelayPool("fastClients", app.defaultRelay.fastClients)
	checkRelayPool("bulkClients", app.defaultRelay.bulkClients)
}

func TestRefreshV2RayHostFlushesIdleConnsOnSameHostReload(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, r.RemoteAddr)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	dir := t.TempDir()
	override := filepath.Join(dir, "mode.override")
	if err := os.WriteFile(override, []byte("metered"), 0o600); err != nil {
		t.Fatal(err)
	}
	v2rayCfgPath := filepath.Join(dir, "config.json")
	writeV2RayCfg := func(port int) {
		t.Helper()
		payload := fmt.Sprintf(`{"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"vnext":[{"address":"sg.example.test","port":%d}]}}]}`, port)
		if err := os.WriteFile(v2rayCfgPath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeV2RayCfg(48961)

	app := NewClientApp(Config{
		OverridePath:    override,
		UpstreamSOCKS5:  "direct",
		V2RayConfigPath: v2rayCfgPath,
	}, nil)
	defer app.closeIdleConnections()

	client := app.directClients[0]
	srvTr := srv.Client().Transport.(*http.Transport)
	client.Transport.(*http.Transport).TLSClientConfig = srvTr.TLSClientConfig.Clone()

	doGet := func() string {
		t.Helper()
		resp, err := client.Get(srv.URL + "/ping")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected status %d", resp.StatusCode)
		}
		return strings.TrimSpace(string(body))
	}

	addr1 := doGet()
	addr2 := doGet()
	if addr1 == "" || addr1 != addr2 {
		t.Fatalf("expected keep-alive connection reuse before reload: addr1=%q addr2=%q", addr1, addr2)
	}

	writeV2RayCfg(26270)
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(v2rayCfgPath, later, later); err != nil {
		t.Fatal(err)
	}
	app.refreshV2RayHost()

	if got := app.activeProxyHost(); got != "sg.example.test" {
		t.Fatalf("activeProxyHost=%q, want sg.example.test", got)
	}
	addr3 := doGet()
	if addr3 == addr1 {
		t.Fatalf("expected idle connection to be flushed on same-host reload, but RemoteAddr stayed %q", addr3)
	}
}
