package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type hubConfig struct {
	AdminAddr string       `json:"admin_addr"`
	Profiles  []hubProfile `json:"profiles"`
	Path      string       `json:"-"`
	ID        string       `json:"-"`
}

type hubProfile struct {
	Name          string   `json:"name"`
	Agents        []string `json:"agents"`
	DataDir       string   `json:"data_dir"`
	ProcessNames  []string `json:"process_names"`
	MagpieCLI     string   `json:"magpie_cli"`
	StartTray     bool     `json:"start_tray"`
	AutoBroadband bool     `json:"auto_broadband"`
	Config        Config   `json:"-"`
	LoadError     string   `json:"-"`
}

func hubPathKey(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func hubResolvePath(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

func hubEndpoint(addr string) (string, int) {
	host, rawPort, err := net.SplitHostPort(addr)
	if err != nil || host == "" || net.ParseIP(host).IsUnspecified() {
		return "", 0
	}
	port, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil {
		return "", 0
	}
	return host, int(port)
}

func hubPort(addr string) int {
	host, port := hubEndpoint(addr)
	if !strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") && !net.ParseIP(host).IsLoopback() {
		return 0
	}
	return port
}

func validHubMagpieCLI(path string) bool {
	if !filepath.IsAbs(path) || strings.HasPrefix(filepath.ToSlash(path), "//") || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	switch strings.ToLower(filepath.Base(path)) {
	case "magpie.com", "magpie.exe", "magpie":
		return true
	}
	return false
}

func (profile *hubProfile) loadInstance() {
	flags := flag.NewFlagSet("hub", flag.ContinueOnError)
	paths := bindInstancePaths(flags)
	args := []string{"-data-dir", profile.DataDir}
	if profile.AutoBroadband {
		args = append(args, "-auto-broadband")
	}
	if err := flags.Parse(args); err != nil {
		profile.LoadError = "无法解析通道参数"
		return
	}
	settings, err := paths.loadConfig(flags, false)
	if err != nil {
		profile.LoadError = "无法读取 config.json，请检查文件及格式"
		return
	}
	settings.CertDir = hubResolvePath(profile.DataDir, settings.CertDir)
	settings.OverridePath = hubResolvePath(profile.DataDir, settings.OverridePath)
	if strings.TrimSpace(settings.RouteOverridePath) == "" {
		settings.RouteOverridePath = defaultRouteOverridePath(settings.OverridePath)
	} else {
		settings.RouteOverridePath = hubResolvePath(profile.DataDir, settings.RouteOverridePath)
	}
	if strings.TrimSpace(settings.RegionHintPath) != "" {
		settings.RegionHintPath = hubResolvePath(profile.DataDir, settings.RegionHintPath)
	}
	if settings.ListenAddr == "" {
		settings.ListenAddr = "127.0.0.1:10828"
	}
	if settings.AdminAddr == "" {
		settings.AdminAddr = "127.0.0.1:10829"
	}
	settings.UpstreamSOCKS5 = resolveUpstreamSOCKS5(settings)
	profile.Config = settings
}

func loadHubConfig(path string) (*hubConfig, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, errors.New("无法解析 Hub 清单路径")
	}
	data, err := os.ReadFile(absolute)
	if err != nil {
		return nil, fmt.Errorf("无法读取 Hub 清单: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff"))))
	decoder.DisallowUnknownFields()
	var manifest hubConfig
	if decoder.Decode(&manifest) != nil || decoder.Decode(new(any)) != io.EOF || len(manifest.Profiles) == 0 {
		return nil, errors.New("Hub 清单格式不正确或未配置通道")
	}
	manifest.Path = absolute
	manifest.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(hubPathKey(absolute))))
	if manifest.AdminAddr == "" {
		manifest.AdminAddr = "127.0.0.1:10849"
	}
	ports := make(map[int]string)
	reserve := func(addr, label string) error {
		port := hubPort(addr)
		if port == 0 || !strings.HasPrefix(addr, "127.0.0.1:") {
			return fmt.Errorf("%s 必须使用 127.0.0.1 和有效端口", label)
		}
		if previous, used := ports[port]; used {
			return fmt.Errorf("%s 与 %s 端口重复 (%d)", label, previous, port)
		}
		ports[port] = label
		return nil
	}
	if err := reserve(manifest.AdminAddr, "Hub admin_addr"); err != nil {
		return nil, err
	}
	names := make(map[string]bool)
	directories := make(map[string]bool)
	var hasMagpie bool
	for index := range manifest.Profiles {
		profile := &manifest.Profiles[index]
		profile.Name = strings.TrimSpace(profile.Name)
		profile.DataDir = strings.TrimSpace(profile.DataDir)
		name := strings.ToLower(profile.Name)
		if name == "" || names[name] || profile.DataDir == "" {
			return nil, fmt.Errorf("第 %d 个通道名称重复或缺少 name、data_dir", index+1)
		}
		names[name] = true
		profile.DataDir = hubResolvePath(filepath.Dir(absolute), profile.DataDir)
		dirKey := hubPathKey(profile.DataDir)
		if resolved, err := filepath.EvalSymlinks(profile.DataDir); err == nil {
			dirKey = hubPathKey(resolved)
		}
		if directories[dirKey] {
			return nil, fmt.Errorf("通道 %s 的 data_dir 与其他通道重复", profile.Name)
		}
		directories[dirKey] = true
		if profile.MagpieCLI != "" {
			if hasMagpie || !validHubMagpieCLI(profile.MagpieCLI) {
				return nil, errors.New("仅一个通道可配置 magpie_cli，须为 magpie.com、magpie.exe 或 magpie 的本地绝对路径")
			}
			hasMagpie = true
		}
		profile.loadInstance()
		if profile.LoadError != "" {
			continue
		}
		if err := reserve(profile.Config.ListenAddr, profile.Name+" listen_addr"); err != nil {
			return nil, err
		}
		if err := reserve(profile.Config.AdminAddr, profile.Name+" admin_addr"); err != nil {
			return nil, err
		}
	}
	for _, profile := range manifest.Profiles {
		upstream := profile.Config.UpstreamSOCKS5
		if profile.LoadError != "" || isDirectUpstream(upstream) {
			continue
		}
		if _, port := hubEndpoint(upstream); port == 0 {
			return nil, fmt.Errorf("通道 %s 的 upstream_socks5 地址或端口无效", profile.Name)
		}
		if target, conflict := ports[hubPort(upstream)]; conflict {
			return nil, fmt.Errorf("通道 %s 的上游代理指向 %s，可能造成回环", profile.Name, target)
		}
	}
	return &manifest, nil
}
