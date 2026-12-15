package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeHubFixture(test *testing.T, path, data string) {
	test.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		test.Fatal(err)
	}
}

func TestLoadHubConfigPathsAndIdentity(test *testing.T) {
	root := test.TempDir()
	path := filepath.Join(root, "Hub", "hub.json")
	primary := filepath.Join(root, "first")
	secondary := filepath.Join(root, "second")
	cli := filepath.Join(root, "Tools", "magpie.com")
	manifest := fmt.Sprintf(`{"profiles":[
		{"name":"Magpie","data_dir":"../first","agents":["Codex"],"process_names":["magpie.exe"],"magpie_cli":%q,"start_tray":true,"auto_broadband":true},
		{"name":"Second","data_dir":%q}
	]}`, cli, secondary)
	writeHubFixture(test, path, "\ufeff"+manifest)
	writeHubFixture(test, filepath.Join(primary, "config.json"), `{"cert_dir":"ca","override_path":"local/mode","direct_relay":true}`)
	writeHubFixture(test, filepath.Join(secondary, "config.json"), `{"listen_addr":"127.0.0.1:30001","admin_addr":"127.0.0.1:30002","auto_broadband":true}`)
	test.Chdir(root)
	loaded, err := loadHubConfig(filepath.Join("Hub", "hub.json"))
	if err != nil {
		test.Fatal(err)
	}
	identity := path
	if runtime.GOOS == "windows" {
		identity = strings.ToLower(path)
	}
	if loaded.Path != path || loaded.ID != fmt.Sprintf("%x", sha256.Sum256([]byte(identity))) || loaded.AdminAddr != "127.0.0.1:10849" || len(loaded.Profiles) != 2 {
		test.Fatal("unexpected hub path, identity, dashboard or profile count")
	}
	first, second := loaded.Profiles[0], loaded.Profiles[1]
	if first.DataDir != primary || first.MagpieCLI != cli || !first.StartTray || !first.AutoBroadband || !first.Config.AutoBroadband || second.Config.AutoBroadband {
		test.Fatal("profile options not isolated")
	}
	if first.Config.CertDir != filepath.Join(primary, "ca") || first.Config.OverridePath != filepath.Join(primary, "local", "mode") || first.Config.UpstreamSOCKS5 != "direct" || first.Config.ListenAddr != "127.0.0.1:10828" || first.Config.AdminAddr != "127.0.0.1:10829" {
		test.Fatal("first profile defaults or relative paths incorrect")
	}
	if second.Config.CertDir != filepath.Join(secondary, "certs") || second.Config.OverridePath != filepath.Join(secondary, "mode.override") || second.Config.UpstreamSOCKS5 != "127.0.0.1:10808" {
		test.Fatal("second profile defaults incorrect")
	}
	writeHubFixture(test, path, strings.Replace(manifest, "Second", "Edited", 1))
	if runtime.GOOS == "windows" {
		path = strings.ToUpper(path)
	}
	edited, err := loadHubConfig(path)
	if err != nil || loaded.ID != edited.ID || edited.Profiles[1].Name != "Edited" {
		test.Fatalf("identity changed after manifest edit: %v", err)
	}
}

func TestLoadHubConfigIsolatesUnreadableProfiles(test *testing.T) {
	root := test.TempDir()
	path := filepath.Join(root, "hub.json")
	writeHubFixture(test, path, `{"profiles":[{"name":"missing","data_dir":"missing"},{"name":"bad","data_dir":"bad","agents":["Agent"],"process_names":["agent.exe"]},{"name":"working","data_dir":"good"}]}`)
	writeHubFixture(test, filepath.Join(root, "bad", "config.json"), `{"relay_psk":"private-value","listen_addr":false}`)
	writeHubFixture(test, filepath.Join(root, "good", "config.json"), `{}`)
	loaded, err := loadHubConfig(path)
	if err != nil || len(loaded.Profiles) != 3 {
		test.Fatalf("unreadable profile interrupted loading: %v", err)
	}
	for _, profile := range loaded.Profiles[:2] {
		if profile.LoadError == "" || strings.Contains(profile.LoadError, "private-value") || strings.Contains(profile.LoadError, root) || profile.Config.ListenAddr != "" {
			test.Fatal("unreadable profile acquired a listener or leaked details")
		}
	}
	bad := loaded.Profiles[1]
	if bad.Name != "bad" || bad.DataDir != filepath.Join(root, "bad") || strings.Join(bad.Agents, "") != "Agent" || strings.Join(bad.ProcessNames, "") != "agent.exe" || loaded.Profiles[2].LoadError != "" || loaded.Profiles[2].Config.ListenAddr == "" {
		test.Fatal("metadata or working profile lost")
	}
}

func TestLoadHubConfigRejectsInvalidManifest(test *testing.T) {
	root := test.TempDir()
	path := filepath.Join(root, "hub.json")
	cli := filepath.Join(root, "magpie.exe")
	for _, manifest := range []string{
		`null`, `{}`, `{"profiles":[]}`, `{"profiles":[{}]}`, `{"profiles":[{"name":" ","data_dir":"one"}]}`,
		`{"profiles":[{"name":"One","data_dir":" "}]}`, `{"profiles":[{"name":"One","data_dir":"one"}]} {}`,
		`{"profiles":[{"name":"One","data_dir":"one","unknown":true}]}`,
		`{"profiles":[{"name":"One","data_dir":"one"},{"name":"one","data_dir":"two"}]}`,
		`{"profiles":[{"name":"One","data_dir":"one"},{"name":"Two","data_dir":"sub/../one"}]}`,
		`{"admin_addr":"0.0.0.0:10849","profiles":[{"name":"One","data_dir":"one"}]}`,
		fmt.Sprintf(`{"profiles":[{"name":"One","data_dir":"one","magpie_cli":%q},{"name":"Two","data_dir":"two","magpie_cli":%q}]}`, cli, cli),
	} {
		writeHubFixture(test, path, manifest)
		if _, err := loadHubConfig(path); err == nil {
			test.Errorf("accepted invalid manifest %s", manifest)
		}
	}
	for _, executable := range []string{"magpie", "magpie.exe", filepath.Join(root, "other.exe"), `\\server\share\magpie.com`, `//server/share/magpie.exe`, cli + " --version"} {
		writeHubFixture(test, path, fmt.Sprintf(`{"profiles":[{"name":"One","data_dir":"one","magpie_cli":%q}]}`, executable))
		if _, err := loadHubConfig(path); err == nil {
			test.Errorf("accepted CLI %q", executable)
		}
	}
}

func TestLoadHubConfigRejectsConflicts(test *testing.T) {
	root := test.TempDir()
	path := filepath.Join(root, "hub.json")
	writeHubFixture(test, path, `{"admin_addr":"127.0.0.1:31000","profiles":[{"name":"One","data_dir":"one"},{"name":"Two","data_dir":"two"}]}`)
	writeHubFixture(test, filepath.Join(root, "two", "config.json"), `{"listen_addr":"127.0.0.1:31001","admin_addr":"127.0.0.1:31002"}`)
	for _, invalid := range []string{
		`{"listen_addr":"0.0.0.0:31003"}`, `{"admin_addr":"192.0.2.1:31003"}`, `{"listen_addr":"127.0.0.1:0"}`,
		`{"listen_addr":"127.0.0.1:31000"}`, `{"admin_addr":"127.0.0.1:31001"}`, `{"listen_addr":"127.0.0.1:10829"}`,
		`{"upstream_socks5":"127.0.0.1:10828"}`, `{"upstream_socks5":"LOCALHOST:31001"}`, `{"upstream_socks5":"[::1]:31002"}`,
		`{"upstream_socks5":"localhost.:31000"}`, `{"listen_addr":"127.0.0.1:10808"}`,
		`{"upstream_socks5":":10828"}`, `{"upstream_socks5":"0.0.0.0:31001"}`, `{"upstream_socks5":"[::]:31000"}`,
		`{"upstream_socks5":"localhost:0"}`, `{"upstream_socks5":"localhost"}`,
	} {
		writeHubFixture(test, filepath.Join(root, "one", "config.json"), invalid)
		if _, err := loadHubConfig(path); err == nil {
			test.Errorf("accepted profile %s", invalid)
		}
	}
	writeHubFixture(test, filepath.Join(root, "one", "config.json"), `{"upstream_socks5":"192.0.2.1:31001"}`)
	if _, err := loadHubConfig(path); err != nil {
		test.Fatalf("remote upstream should not conflict with a local port: %v", err)
	}
}

func TestHubPort(test *testing.T) {
	for addr, want := range map[string]int{
		"127.0.0.1:10808": 10808, "localhost:10809": 10809, "[::1]:443": 443, "[::ffff:127.0.0.1]:80": 80,
		"127.0.0.1:65536": 0, "127.0.0.1:-1": 0, "127.0.0.1:0": 0, "127.0.0.1:http": 0, "127.0.0.1": 0,
		"localhost.example.org:443": 0, "203.0.113.1:443": 0, "0.0.0.0:80": 0, ":443": 0, "direct": 0,
	} {
		if actual := hubPort(addr); actual != want {
			test.Errorf("hubPort(%q) = %d, want %d", addr, actual, want)
		}
	}
}
