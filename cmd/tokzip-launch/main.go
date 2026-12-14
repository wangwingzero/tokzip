package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

var Version = "dev"

type launchOptions struct {
	showVersion   bool
	dryRun        bool
	noStart       bool
	wait          bool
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

func directProxy(rawProxy string) bool {
	return strings.EqualFold(strings.TrimSpace(rawProxy), "direct")
}

func parseHostPort(rawProxy string) string {
	s := strings.TrimSpace(rawProxy)
	if s == "" || directProxy(s) {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return s
}

func profileSettings(configPath string, opts launchOptions) (string, string, error) {
	type clientProfile struct {
		ListenAddr string `json:"listen_addr"`
		CertDir    string `json:"cert_dir"`
	}
	var profile *clientProfile
	data, err := os.ReadFile(configPath)
	if err == nil {
		data = bytes.TrimPrefix(data, []byte("\ufeff"))
		if err := json.Unmarshal(data, &profile); err != nil {
			return "", "", fmt.Errorf("invalid config.json")
		}
	} else if !os.IsNotExist(err) {
		return "", "", err
	}
	if profile == nil {
		if opts.clientDir != "" && opts.proxyURL == "" {
			return "", "", fmt.Errorf("--client-dir requires a config.json object or an explicit --proxy")
		}
		profile = &clientProfile{}
	}
	proxyURL := opts.proxyURL
	if proxyURL == "" {
		address := strings.TrimSpace(profile.ListenAddr)
		if address == "" {
			address = "127.0.0.1:10828"
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil || port == "" {
			return "", "", fmt.Errorf("invalid listen_addr in config.json")
		}
		switch host {
		case "", "0.0.0.0":
			host = "127.0.0.1"
		case "::":
			host = "::1"
		}
		proxyURL = "http://" + net.JoinHostPort(host, port)
	}
	certDir := strings.TrimSpace(profile.CertDir)
	if certDir == "" {
		certDir = "certs"
	}
	if !filepath.IsAbs(certDir) {
		certDir = filepath.Join(filepath.Dir(configPath), certDir)
	}
	return proxyURL, filepath.Join(certDir, "ca.cer"), nil
}

func unsupportedBatchArgs(target string, args []string) bool {
	extension := strings.ToLower(filepath.Ext(target))
	if runtime.GOOS != "windows" || (extension != ".cmd" && extension != ".bat") {
		return false
	}
	const special = "\r\n\"&|<>^%!()"
	if strings.ContainsAny(target, special) {
		return true
	}
	for _, arg := range args {
		if arg == "" || strings.ContainsAny(arg, special+" \t,;=") {
			return true
		}
	}
	return false
}

func main() {
	opts := parseArgs(os.Args[1:])
	if opts.showVersion {
		fmt.Printf("tokzip-launch %s\n", Version)
		return
	}

	targetExe := opts.execTarget
	isCustomExec := targetExe != ""
	if !isCustomExec {
		targetExe = defaultAntigravityPath()
	}
	resolved, resolveErr := exec.LookPath(targetExe)
	if resolveErr == nil {
		resolved, resolveErr = filepath.Abs(resolved)
	}
	if resolveErr == nil {
		targetExe = resolved
	} else if !opts.dryRun {
		fmt.Fprintf(os.Stderr, "tokzip-launch: target executable not found: %v\n", resolveErr)
		fmt.Fprintf(os.Stderr, "Usage: %s [--wait] --exec /path/to/your-ai-tool [-- tool args...]\n", filepath.Base(os.Args[0]))
		os.Exit(2)
	}
	if unsupportedBatchArgs(targetExe, opts.passThrough) {
		fmt.Fprintln(os.Stderr, "tokzip-launch: unsupported Windows batch arguments; use a native .exe or node.exe with the script path")
		os.Exit(2)
	}

	accelDir := opts.clientDir
	if accelDir == "" {
		accelDir = defaultClientDir()
	}
	accelDir, err := filepath.Abs(accelDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tokzip-launch: invalid client directory: %v\n", err)
		os.Exit(2)
	}
	clientExe := filepath.Join(accelDir, clientBinaryName())
	clientCfg := filepath.Join(accelDir, "config.json")
	proxyURL, caCerPath, err := profileSettings(clientCfg, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tokzip-launch: cannot load profile: %v\n", err)
		os.Exit(2)
	}
	proxyHostPort := parseHostPort(proxyURL)
	fallbackProxy := opts.fallbackProxy

	// Ensure tokzip-client is listening on proxyHostPort
	portReady := proxyHostPort != "" && tcpReady(proxyHostPort, 300*time.Millisecond)
	if !opts.dryRun && !opts.noStart && proxyHostPort != "" && !portReady && fileExists(clientExe) && fileExists(clientCfg) {
		clientArgs := []string{"-config", clientCfg}
		if opts.clientDir != "" {
			clientArgs = append(clientArgs, "-data-dir", accelDir)
		}
		cmd := exec.Command(clientExe, clientArgs...)
		cmd.Dir = accelDir
		detachCmd(cmd)
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "tokzip-launch: failed to start client: %v\n", err)
		} else {
			_ = cmd.Process.Release()
			deadline := time.Now().Add(2500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if tcpReady(proxyHostPort, 200*time.Millisecond) {
					portReady = true
					break
				}
				time.Sleep(150 * time.Millisecond)
			}
		}
	}

	effectiveProxy := proxyURL
	if !portReady && !opts.dryRun && !directProxy(proxyURL) {
		if directProxy(fallbackProxy) {
			effectiveProxy = "direct"
		} else if fbHost := parseHostPort(fallbackProxy); fbHost != "" && tcpReady(fbHost, 250*time.Millisecond) {
			effectiveProxy = fallbackProxy
		} else {
			fmt.Fprintln(os.Stderr, "tokzip-launch: proxy and fallback unavailable; use --fallback-proxy direct to allow direct access")
			os.Exit(4)
		}
	}

	extraCA := ""
	if !directProxy(effectiveProxy) && fileExists(caCerPath) {
		extraCA = caCerPath
		if existing := os.Getenv("NODE_EXTRA_CA_CERTS"); existing != "" && filepath.Clean(existing) != caCerPath &&
			(runtime.GOOS != "windows" || !strings.EqualFold(filepath.Clean(existing), caCerPath)) {
			fmt.Fprintln(os.Stderr, "tokzip-launch: keeping existing NODE_EXTRA_CA_CERTS; the selected profile CA differs and will not be injected")
			extraCA = ""
		}
	}

	args := opts.passThrough
	if !isCustomExec {
		args = buildLaunchArgs(effectiveProxy, opts.passThrough)
	} else if separator := slices.Index(args, "--"); separator >= 0 {
		args = slices.Delete(args, separator, separator+1)
	}

	if opts.dryRun {
		fmt.Printf("client dir       : %s (clientExists=%v)\n", accelDir, fileExists(clientExe))
		fmt.Printf("exec target      : %s (exeExists=%v)\n", targetExe, resolveErr == nil)
		fmt.Printf("proxy ready      : %v (%s)\n", portReady, proxyHostPort)
		fmt.Printf("effective proxy  : %s\n", effectiveProxy)
		fmt.Printf("node extra CA    : %s\n", extraCA)
		fmt.Printf("launch args      : %v\n", args)
		return
	}

	cmd := exec.Command(targetExe, args...)
	cmd.Env = buildCleanEnv(effectiveProxy, extraCA)
	if !isCustomExec {
		cmd.Dir = filepath.Dir(targetExe)
	}
	if !isCustomExec && !opts.wait {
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
	if !opts.wait {
		_ = cmd.Process.Release()
		return
	}
	if err := cmd.Wait(); err != nil {
		if failure, ok := err.(*exec.ExitError); ok && failure.ExitCode() >= 0 {
			os.Exit(failure.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "tokzip-launch: waiting for target: %v\n", err)
		os.Exit(3)
	}
}

func parseArgs(raw []string) launchOptions {
	opts := launchOptions{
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
		if a == "--no-start" || a == "-no-start" {
			opts.noStart = true
			continue
		}
		if a == "--wait" || a == "-wait" {
			opts.wait = true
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
	if !hasProxy && directProxy(proxyAddr) {
		out = append(out, "--no-proxy-server")
	} else if !hasProxy {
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
		"NO_PROXY":                   true,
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
		if skip[strings.ToUpper(k)] {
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
	if !directProxy(proxyAddr) {
		out = append(out, "HTTP_PROXY="+proxyAddr, "HTTPS_PROXY="+proxyAddr,
			"http_proxy="+proxyAddr, "https_proxy="+proxyAddr)
	}
	out = append(out, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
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
