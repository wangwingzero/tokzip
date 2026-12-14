package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var Version = "dev"

type launchOptions struct {
	showVersion   bool
	dryRun        bool
	execTarget    string
	proxyURL      string
	fallbackProxy string
	clientDir     string
	passThrough   []string
}

func defaultClientDir() string {
	la := os.Getenv("LOCALAPPDATA")
	if la == "" {
		home, _ := os.UserHomeDir()
		la = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(la, "tokzip")
}

func clientBinaryName() string {
	if runtime.GOOS == "windows" {
		return "tokzip-client.exe"
	}
	return "tokzip-client"
}

func defaultAntigravityPath() string {
	switch runtime.GOOS {
	case "windows":
		la := os.Getenv("LOCALAPPDATA")
		if la == "" {
			home, _ := os.UserHomeDir()
			la = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(la, "Programs", "antigravity", "Antigravity.exe")
	case "darwin":
		return "/Applications/Antigravity.app/Contents/MacOS/Antigravity"
	default:
		if p, err := exec.LookPath("antigravity"); err == nil {
			return p
		}
		return "/usr/bin/antigravity"
	}
}

func parseHostPort(rawProxy string) string {
	s := strings.TrimSpace(rawProxy)
	if s == "" || strings.EqualFold(s, "direct") {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return s
}

func main() {
	opts := parseArgs(os.Args[1:])
	if opts.showVersion {
		fmt.Printf("tokzip-launch %s\n", Version)
		return
	}

	accelDir := opts.clientDir
	if accelDir == "" {
		accelDir = defaultClientDir()
	}
	clientExe := filepath.Join(accelDir, clientBinaryName())
	clientCfg := filepath.Join(accelDir, "config.json")
	caCerPath := filepath.Join(accelDir, "certs", "ca.cer")

	proxyURL := opts.proxyURL
	if proxyURL == "" {
		proxyURL = "http://127.0.0.1:10828"
	}
	proxyHostPort := parseHostPort(proxyURL)
	fallbackProxy := opts.fallbackProxy

	// Ensure tokzip-client is listening on proxyHostPort
	portReady := proxyHostPort != "" && tcpReady(proxyHostPort, 300*time.Millisecond)
	if !opts.dryRun && proxyHostPort != "" && !portReady && fileExists(clientExe) && fileExists(clientCfg) {
		cmd := exec.Command(clientExe, "-config", clientCfg)
		cmd.Dir = accelDir
		detachCmd(cmd)
		_ = cmd.Start()
		deadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if tcpReady(proxyHostPort, 200*time.Millisecond) {
				portReady = true
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
	}

	effectiveProxy := proxyURL
	if !portReady && !opts.dryRun && fallbackProxy != "" && !strings.EqualFold(fallbackProxy, "direct") {
		if fbHost := parseHostPort(fallbackProxy); fbHost != "" && tcpReady(fbHost, 250*time.Millisecond) {
			effectiveProxy = fallbackProxy
		}
	}

	extraCA := ""
	if fileExists(caCerPath) {
		extraCA = caCerPath
	}
	env := buildCleanEnv(effectiveProxy, extraCA)

	targetExe := opts.execTarget
	isCustomExec := targetExe != ""
	if targetExe == "" {
		targetExe = defaultAntigravityPath()
	}
	targetDir := filepath.Dir(targetExe)

	var args []string
	if isCustomExec {
		args = append([]string(nil), opts.passThrough...)
	} else {
		args = buildLaunchArgs(effectiveProxy, opts.passThrough)
	}

	if opts.dryRun {
		fmt.Printf("client dir       : %s (clientExists=%v)\n", accelDir, fileExists(clientExe))
		fmt.Printf("exec target      : %s (exeExists=%v)\n", targetExe, fileExists(targetExe))
		fmt.Printf("proxy ready      : %v (%s)\n", portReady, proxyHostPort)
		fmt.Printf("effective proxy  : %s\n", effectiveProxy)
		fmt.Printf("node extra CA    : %s\n", extraCA)
		fmt.Printf("launch args      : %v\n", args)
		return
	}

	if !fileExists(targetExe) {
		fmt.Fprintf(os.Stderr, "tokzip-launch: target executable not found: %s\n", targetExe)
		fmt.Fprintf(os.Stderr, "Usage: %s --exec /path/to/your-ai-tool [tool args...]\n", filepath.Base(os.Args[0]))
		os.Exit(2)
	}
	cmd := exec.Command(targetExe, args...)
	cmd.Dir = targetDir
	cmd.Env = env
	if !isCustomExec {
		detachCmd(cmd)
	} else {
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "tokzip-launch: failed to start %s: %v\n", targetExe, err)
		os.Exit(3)
	}
	if isCustomExec {
		// If launching a terminal/CLI or GUI app synchronously? No: keep launcher non-blocking for GUI, or check?
		// Wait: previous behavior always returned immediately via cmd.Start(), preserving zero-hang launcher semantics.
	}
}

func parseArgs(raw []string) launchOptions {
	opts := launchOptions{
		proxyURL:      "http://127.0.0.1:10828",
		fallbackProxy: "http://127.0.0.1:10808",
	}
	takeVal := func(idx *int, flagName, prefix string) (string, bool) {
		a := raw[*idx]
		if a == flagName || a == prefix {
			if *idx+1 < len(raw) {
				*idx++
				return raw[*idx], true
			}
			return "", true
		}
		if strings.HasPrefix(a, flagName+"=") {
			return strings.TrimPrefix(a, flagName+"="), true
		}
		if strings.HasPrefix(a, prefix+"=") {
			return strings.TrimPrefix(a, prefix+"="), true
		}
		return "", false
	}

	for i := 0; i < len(raw); i++ {
		a := raw[i]
		if a == "--" {
			opts.passThrough = append(opts.passThrough, raw[i:]...)
			break
		}
		if a == "--version" || a == "-version" {
			opts.showVersion = true
			continue
		}
		if a == "--dry-run" || a == "-dry-run" {
			opts.dryRun = true
			continue
		}
		if v, ok := takeVal(&i, "--exec", "-exec"); ok {
			opts.execTarget = v
			continue
		}
		if v, ok := takeVal(&i, "--proxy", "-proxy"); ok {
			opts.proxyURL = v
			continue
		}
		if v, ok := takeVal(&i, "--fallback-proxy", "-fallback-proxy"); ok {
			opts.fallbackProxy = v
			continue
		}
		if v, ok := takeVal(&i, "--client-dir", "-client-dir"); ok {
			opts.clientDir = v
			continue
		}
		opts.passThrough = append(opts.passThrough, a)
	}
	return opts
}

func hasFlag(args []string, names ...string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		for _, n := range names {
			if a == n || strings.HasPrefix(a, n+"=") {
				return true
			}
		}
	}
	return false
}

func buildLaunchArgs(proxyAddr string, passThrough []string) []string {
	hasProxy := hasFlag(passThrough, "--proxy-server", "--proxy-pac-url", "--no-proxy-server")
	hasBypass := hasFlag(passThrough, "--proxy-bypass-list")

	var out []string
	if !hasProxy {
		out = append(out, "--proxy-server="+proxyAddr)
		if !hasBypass {
			out = append(out, "--proxy-bypass-list=<local>;127.0.0.0/8;::1/128")
		}
	}
	out = append(out, passThrough...)
	return out
}

func buildCleanEnv(proxyAddr string, extraCAPath string) []string {
	skip := map[string]bool{
		"ELECTRON_RUN_AS_NODE":       true,
		"ELECTRON_NO_ATTACH_CONSOLE": true,
		"HTTP_PROXY":                 true,
		"HTTPS_PROXY":                true,
		"ALL_PROXY":                  true,
		"http_proxy":                 true,
		"https_proxy":                true,
		"all_proxy":                  true,
		"NO_PROXY":                   true,
		"no_proxy":                   true,
	}
	var noProxy string
	hasExtraCA := false
	var out []string
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if strings.EqualFold(k, "NO_PROXY") && v != "" {
			noProxy = v
		}
		if strings.EqualFold(k, "NODE_EXTRA_CA_CERTS") && v != "" {
			hasExtraCA = true
		}
		if skip[k] {
			continue
		}
		out = append(out, kv)
	}
	for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
		if !strings.Contains(noProxy, h) {
			if noProxy == "" {
				noProxy = h
			} else {
				noProxy += "," + h
			}
		}
	}
	out = append(out,
		"HTTP_PROXY="+proxyAddr,
		"HTTPS_PROXY="+proxyAddr,
		"http_proxy="+proxyAddr,
		"https_proxy="+proxyAddr,
		"NO_PROXY="+noProxy,
		"no_proxy="+noProxy,
	)
	if extraCAPath != "" && !hasExtraCA {
		out = append(out, "NODE_EXTRA_CA_CERTS="+extraCAPath)
	}
	return out
}

func tcpReady(addr string, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
