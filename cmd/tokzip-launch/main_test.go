package main

import (
	"reflect"
	"testing"
)

func TestParseArgsPassthroughFlags(t *testing.T) {
	in := []string{
		"--reuse-window",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=38999",
	}
	opts := parseArgs(in)
	if opts.dryRun || opts.execTarget != "" || opts.showVersion {
		t.Fatalf("expected dryRun=false execTarget='' showVersion=false, got %+v", opts)
	}
	if !reflect.DeepEqual(opts.passThrough, in) {
		t.Fatalf("parseArgs mismatch: got=%v want=%v", opts.passThrough, in)
	}
}

func TestParseArgsDryRunMixedAndSeparator(t *testing.T) {
	in := []string{
		"--reuse-window",
		"--dry-run",
		"--remote-debugging-port=38999",
		"--",
		"--dry-run",
	}
	opts := parseArgs(in)
	if !opts.dryRun || opts.execTarget != "" {
		t.Fatalf("expected dryRun=true execTarget='', got %+v", opts)
	}
	want := []string{
		"--reuse-window",
		"--remote-debugging-port=38999",
		"--",
		"--dry-run",
	}
	if !reflect.DeepEqual(opts.passThrough, want) {
		t.Fatalf("parseArgs mismatch: got=%v want=%v", opts.passThrough, want)
	}
}

func TestBuildLaunchArgs(t *testing.T) {
	proxyAddr := "http://127.0.0.1:10828"
	pass := []string{
		"--reuse-window",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=38999",
	}
	got := buildLaunchArgs(proxyAddr, pass)
	want := []string{
		"--proxy-server=http://127.0.0.1:10828",
		"--proxy-bypass-list=<local>;127.0.0.0/8;::1/128",
		"--reuse-window",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=38999",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildLaunchArgs absent mismatch: got=%v want=%v", got, want)
	}

	callerProxy := []string{
		"--reuse-window",
		"--proxy-server=http://127.0.0.1:10808",
		"--remote-debugging-port=38999",
	}
	got2 := buildLaunchArgs(proxyAddr, callerProxy)
	if !reflect.DeepEqual(got2, callerProxy) {
		t.Fatalf("buildLaunchArgs caller proxy mismatch: got=%v want=%v", got2, callerProxy)
	}
}

func TestParseArgsExecProxyAndVersion(t *testing.T) {
	in := []string{
		"--exec", `C:\Apps\MyTool\tool.exe`,
		"--proxy=http://127.0.0.1:19999",
		"--fallback-proxy", "direct",
		"--client-dir", "/tmp/tokzip",
		"--foo",
	}
	opts := parseArgs(in)
	if opts.dryRun || opts.execTarget != `C:\Apps\MyTool\tool.exe` ||
		opts.proxyURL != "http://127.0.0.1:19999" ||
		opts.fallbackProxy != "direct" ||
		opts.clientDir != "/tmp/tokzip" {
		t.Fatalf("unexpected opts: %+v", opts)
	}
	if !reflect.DeepEqual(opts.passThrough, []string{"--foo"}) {
		t.Fatalf("pass mismatch: got=%v", opts.passThrough)
	}

	in2 := []string{"--dry-run", `--exec=C:\Apps\MyTool\tool.exe`, "--bar", "--", "--exec", "ignored"}
	opts2 := parseArgs(in2)
	if !opts2.dryRun || opts2.execTarget != `C:\Apps\MyTool\tool.exe` {
		t.Fatalf("dry-run + --exec= mismatch: %+v", opts2)
	}
	want2 := []string{"--bar", "--", "--exec", "ignored"}
	if !reflect.DeepEqual(opts2.passThrough, want2) {
		t.Fatalf("pass2 mismatch: got=%v want=%v", opts2.passThrough, want2)
	}

	opts3 := parseArgs([]string{"--version"})
	if !opts3.showVersion {
		t.Fatalf("expected showVersion=true")
	}
}
