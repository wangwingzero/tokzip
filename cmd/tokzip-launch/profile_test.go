package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFixture(test *testing.T, path, contents string) {
	test.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		test.Fatal(err)
	}
}

func copyTestProgram(test *testing.T, path string) {
	test.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(testExecutable(test))
	if err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0o700); err != nil {
		test.Fatal(err)
	}
}

func TestClientStartupOptions(test *testing.T) {
	for _, scenario := range []struct {
		name   string
		custom bool
		block  string
	}{
		{"custom", true, ""}, {"legacy", false, ""}, {"no-start", true, "--no-start"}, {"dry-run", true, "--dry-run"},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			project := test.TempDir()
			directory := filepath.Join(project, "tokzip")
			args := []string{"--proxy", "http://127.0.0.1:65536", "--fallback-proxy=", "--exec", testExecutable(test)}
			if scenario.custom {
				directory = filepath.Join(project, "test profile")
				args = append(args, "--client-dir", "test profile")
			}
			if scenario.block != "" {
				args = append(args, scenario.block)
			}
			config := filepath.Join(directory, "config.json")
			writeFixture(test, config, `{}`)
			copyTestProgram(test, filepath.Join(directory, clientBinaryName()))
			code, output := runLauncher(test, project, args...)
			wantCode := 4
			if scenario.block == "--dry-run" {
				wantCode = 0
			}
			if code != wantCode || strings.Contains(output, "target=[") {
				test.Fatalf("unexpected target launch or status: exit=%d, output=%q", code, output)
			}
			marker, err := os.ReadFile(filepath.Join(directory, "test-client-args"))
			if scenario.block != "" {
				if !os.IsNotExist(err) {
					test.Fatalf("client was not suppressed: args=%q, err=%v", marker, err)
				}
				return
			}
			want := []string{"-config", config}
			if scenario.custom {
				want = append(want, "-data-dir", directory)
			}
			actual := strings.Split(string(marker), "\n")
			if err != nil || len(actual) != len(want) {
				test.Fatalf("client arguments=%q, err=%v; want %q", actual, err, want)
			}
			for index := 0; index < len(want); index += 2 {
				if actual[index] != want[index] || !filepath.IsAbs(actual[index+1]) {
					test.Fatalf("client arguments=%q; want ordered flags and absolute paths for %q", actual, want)
				}
				gotFile, gotErr := os.Stat(actual[index+1])
				wantFile, wantErr := os.Stat(want[index+1])
				if gotErr != nil || wantErr != nil || !os.SameFile(gotFile, wantFile) {
					test.Fatalf("%s: got %q (%v), want %q (%v)", want[index], actual[index+1], gotErr, want[index+1], wantErr)
				}
			}
		})
	}
}

func TestProfileAddressesAndCA(test *testing.T) {
	project := test.TempDir()
	directory := filepath.Join(project, "test profile")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()
	endpoint := listener.Addr().String()
	test.Setenv("TOKZIP_TEST_NODE_CA", "show")
	test.Setenv("NODE_EXTRA_CA_CERTS", "")
	for _, certDir := range []string{"custom CA", filepath.Join(project, "absolute CA"), ""} {
		settings, err := json.Marshal(map[string]string{"listen_addr": endpoint, "cert_dir": certDir})
		if err != nil {
			test.Fatal(err)
		}
		writeFixture(test, filepath.Join(directory, "config.json"), string(settings))
		if certDir == "" {
			certDir = "certs"
		}
		if !filepath.IsAbs(certDir) {
			certDir = filepath.Join(directory, certDir)
		}
		certificate := filepath.Join(certDir, "ca.cer")
		writeFixture(test, certificate, "placeholder")
		args := []string{"--client-dir", directory, "--no-start", "--fallback-proxy=", "--exec", testExecutable(test), "--wait"}
		code, output := runLauncher(test, project, append(args, "--proxy", "http://"+endpoint)...)
		if code != 7 || !strings.Contains(output, "ca="+certificate+"\n") || strings.Contains(output, "NODE_EXTRA_CA_CERTS") {
			test.Errorf("explicit proxy CA: exit=%d, output=%q", code, output)
		}
		code, output = runLauncher(test, project, args...)
		if code != 7 || !strings.Contains(output, "ca="+certificate+"\n") || !strings.Contains(output, "proxy=http://"+endpoint+"\n") {
			test.Errorf("config defaults: exit=%d, output=%q", code, output)
		}
		code, output = runLauncher(test, project, append(args, "--proxy", "direct")...)
		if code != 7 || !strings.HasSuffix(output, "project=true proxy=\n") {
			test.Errorf("explicit direct: exit=%d, output=%q", code, output)
		}
	}
	test.Setenv("NODE_EXTRA_CA_CERTS", "existing-user-ca")
	code, output := runLauncher(test, project, "--proxy", "http://"+endpoint, "--client-dir", directory, "--wait", "--exec", testExecutable(test))
	if code != 7 || !strings.Contains(output, "ca=existing-user-ca\n") || !strings.Contains(output, "NODE_EXTRA_CA_CERTS") {
		test.Errorf("existing user CA: exit=%d, output=%q", code, output)
	}
}

func TestProfileEndpointDefaults(test *testing.T) {
	path := filepath.Join(test.TempDir(), "config.json")
	for _, scenario := range []struct{ config, override, want string }{
		{"", "", "http://127.0.0.1:10828"},
		{`{}`, "", "http://127.0.0.1:10828"},
		{`{"listen_addr":"[::1]:23000"}`, "", "http://[::1]:23000"},
		{`{"listen_addr":"0.0.0.0:23001"}`, "", "http://127.0.0.1:23001"},
		{`{"listen_addr":"[::]:23002"}`, "", "http://[::1]:23002"},
		{`{"listen_addr":"127.0.0.1:23003"}`, "http://127.0.0.1:23004", "http://127.0.0.1:23004"},
		{`{"listen_addr":"broken"}`, "", ""},
		{`{`, "", ""},
	} {
		if scenario.config != "" {
			writeFixture(test, path, scenario.config)
		}
		proxy, _, err := profileSettings(path, launchOptions{proxyURL: scenario.override})
		if proxy != scenario.want || (err != nil) != (scenario.want == "") {
			test.Errorf("%+v: proxy=%q, err=%v", scenario, proxy, err)
		}
	}
}

func TestSelectedProfileConfigRequired(test *testing.T) {
	path := filepath.Join(test.TempDir(), "selected", "config.json")
	for _, config := range []string{"", " \nnull\r\n", "\ufeffnull"} {
		if config != "" {
			writeFixture(test, path, config)
		}
		opts := parseArgs([]string{"--client-dir", filepath.Dir(path)})
		proxy, _, err := profileSettings(path, opts)
		if err == nil || !strings.Contains(err.Error(), "config.json") || proxy != "" {
			test.Errorf("selected config %q without proxy: proxy=%q, err=%v", config, proxy, err)
		}
		opts = parseArgs([]string{"--client-dir", filepath.Dir(path), "--proxy", "direct"})
		proxy, _, err = profileSettings(path, opts)
		if err != nil || proxy != "direct" {
			test.Errorf("selected config %q with explicit proxy: proxy=%q, err=%v", config, proxy, err)
		}
	}
}

func TestProfileConfigBOM(test *testing.T) {
	directory := test.TempDir()
	path := filepath.Join(directory, "config.json")
	const contents = `{"listen_addr":"127.0.0.1:23021","cert_dir":"local CA"}`
	for _, override := range []string{"", "direct"} {
		opts := launchOptions{clientDir: directory, proxyURL: override}
		writeFixture(test, path, "\ufeff"+contents)
		proxy, certificate, err := profileSettings(path, opts)
		want := override
		if want == "" {
			want = "http://127.0.0.1:23021"
		}
		if err != nil || proxy != want || certificate != filepath.Join(directory, "local CA", "ca.cer") {
			test.Errorf("single BOM: proxy=%q, certificate=%q, err=%v", proxy, certificate, err)
		}
		for _, invalid := range []string{"\ufeff\ufeff" + contents, "\ufeff{", contents + "{}", "", "[]"} {
			writeFixture(test, path, invalid)
			if _, _, err := profileSettings(path, opts); err == nil {
				test.Errorf("accepted invalid config %q with proxy %q", invalid, override)
			}
		}
	}
}

func TestWindowsExecCompatibility(test *testing.T) {
	if runtime.GOOS != "windows" {
		test.Skip("Windows command and installer layout")
	}
	project := test.TempDir()
	target := filepath.Join(project, "demo app", "fake shim.cmd")
	writeFixture(test, target, "@echo off\r\necho shim=%~1\r\nexit /b 9\r\n")
	code, output := runLauncher(test, project, "--wait", "--exec", target, "--proxy", "direct", "--", "--version")
	if code != 9 || strings.TrimSpace(output) != "shim=--version" {
		test.Errorf("simple cmd shim: exit=%d, output=%q", code, output)
	}
	for _, argument := range []string{"two words", "cost=10%"} {
		code, output = runLauncher(test, project, "--wait", "--exec", target, "--proxy", "direct", "--", argument)
		if code != 2 || !strings.Contains(output, "node.exe") || strings.Contains(output, "shim=") {
			test.Errorf("unsupported cmd arguments: exit=%d, output=%q", code, output)
		}
	}
	copyTestProgram(test, filepath.Join(project, "Programs", "antigravity", "Antigravity.exe"))
	code, output = runLauncher(test, project, "--wait", "--proxy", "direct", "--no-start", "--reuse-window", "--", "--wait")
	if code != 7 || !strings.Contains(output, `target=["--no-proxy-server" "--reuse-window" "--" "--wait"] project=false`) {
		test.Errorf("Antigravity args: exit=%d, output=%q", code, output)
	}
}
