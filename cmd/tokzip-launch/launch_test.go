package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMain(suite *testing.M) {
	switch os.Getenv("TOKZIP_TEST_PROGRAM") {
	case "launcher":
		os.Setenv("TOKZIP_TEST_PROGRAM", "target")
		main()
		os.Exit(0)
	case "target":
		if filepath.Base(os.Args[0]) == clientBinaryName() {
			if err := os.WriteFile("test-client-args", []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
				os.Exit(8)
			}
			os.Exit(0)
		}
		if os.Getenv("TOKZIP_TEST_NODE_CA") == "show" {
			fmt.Printf("ca=%s\n", os.Getenv("NODE_EXTRA_CA_CERTS"))
		}
		cwd, _ := os.Stat(".")
		project, _ := os.Stat(os.Getenv("LOCALAPPDATA"))
		fmt.Printf("target=%q project=%t proxy=%s\n", os.Args[1:], os.SameFile(cwd, project), os.Getenv("HTTP_PROXY"))
		os.Exit(7)
	}
	os.Exit(suite.Run())
}

func testExecutable(test *testing.T) string {
	test.Helper()
	binary, err := os.Executable()
	if err != nil {
		test.Fatal(err)
	}
	return binary
}

func runLauncher(test *testing.T, project string, args ...string) (int, string) {
	test.Helper()
	binary := testExecutable(test)
	command := exec.Command(binary, args...)
	command.Dir = project
	command.Env = append(os.Environ(), "TOKZIP_TEST_PROGRAM=launcher", "LOCALAPPDATA="+project,
		"PATH="+filepath.Dir(binary), "HTTP_PROXY=unwanted")
	output, err := command.CombinedOutput()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			return failure.ExitCode(), string(output)
		}
		test.Fatal(err)
	}
	return 0, string(output)
}

func TestDirectMode(test *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "https_proxy", "All_Proxy"} {
		test.Setenv(name, "unwanted")
	}
	for _, entry := range buildCleanEnv("direct", "") {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
			test.Errorf("direct mode retained %s", name)
		}
	}
	if args := buildLaunchArgs("direct", []string{"--reuse-window"}); !reflect.DeepEqual(args, []string{"--no-proxy-server", "--reuse-window"}) {
		test.Errorf("direct IDE args = %v", args)
	}
}

func TestExecWaitAndPassthrough(test *testing.T) {
	project := test.TempDir()
	binary := testExecutable(test)
	relative, err := filepath.Rel(project, binary)
	if err != nil {
		test.Fatal(err)
	}
	for _, target := range []string{binary, relative, filepath.Base(binary)} {
		code, output := runLauncher(test, project, "--proxy", "direct", "--wait", "--exec", target, "--", "--version", "--dry-run", "--", "--wait")
		if code != 7 || strings.TrimSpace(output) != `target=["--version" "--dry-run" "--" "--wait"] project=true proxy=` {
			test.Errorf("target %q: exit=%d, output=%q", target, code, output)
		}
	}
}

func TestExecNonblockingAndDryRun(test *testing.T) {
	project := test.TempDir()
	binary := testExecutable(test)
	code, output := runLauncher(test, project, "--proxy", "direct", "--exec", binary)
	if code != 0 || !strings.Contains(output, "target=[] project=true") {
		test.Errorf("nonblocking: exit=%d, output=%q", code, output)
	}
	code, output = runLauncher(test, project, "--proxy", "direct", "--dry-run", "--wait", "--exec", filepath.Base(binary))
	if code != 0 || !strings.Contains(output, "exeExists=true") || strings.Contains(output, "target=[]") {
		test.Errorf("dry run: exit=%d, output=%q", code, output)
	}
}

func TestProxyFallback(test *testing.T) {
	project := test.TempDir()
	binary := testExecutable(test)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		test.Fatal(err)
	}
	defer listener.Close()
	ready := "http://" + listener.Addr().String()
	const unavailable = "http://127.0.0.1:65536"
	for _, scenario := range []struct{ primary, backup, want string }{
		{ready, "direct", ready}, {unavailable, ready, ready}, {unavailable, "direct", ""}, {"direct", ready, ""},
	} {
		code, output := runLauncher(test, project, "--proxy", scenario.primary, "--fallback-proxy", scenario.backup, "--exec", binary, "--wait")
		if code != 7 || strings.TrimSpace(output) != "target=[] project=true proxy="+scenario.want {
			test.Errorf("%+v: exit=%d, output=%q", scenario, code, output)
		}
	}
	for _, backup := range []string{unavailable, ""} {
		code, output := runLauncher(test, project, "--proxy", unavailable, "--fallback-proxy="+backup, "--exec", binary)
		if code != 4 || !strings.Contains(output, "proxy") || strings.Contains(output, "target=[]") {
			test.Errorf("unavailable: exit=%d, output=%q", code, output)
		}
	}
}
