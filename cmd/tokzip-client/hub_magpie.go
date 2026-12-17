package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const magpieProxyReady = "Magpie 已指向本地代理"
const magpieTimeout = 5 * time.Second
const magpieRestoreTimeout = 12 * time.Second

var errMagpieOffline = errors.New("Magpie 本地网关未响应")

type magpieBridge struct {
	executable string
	statePath  string
	proxyURL   string
	manual     bool
	trayTried  bool
	run        func(context.Context, ...string) ([]byte, error)
	launch     func(string) error
}

func newMagpieBridge(executable, statePath, proxyURL string) *magpieBridge {
	bridge := &magpieBridge{executable: executable, statePath: statePath, proxyURL: proxyURL, launch: launchMagpieTray}
	bridge.run = func(ctx context.Context, args ...string) ([]byte, error) {
		command := exec.CommandContext(ctx, executable, args...)
		command.WaitDelay = 200 * time.Millisecond
		hideHubWindow(command)
		output, err := command.Output()
		if err != nil {
			var exit *exec.ExitError
			if len(args) == 1 && args[0] == "healthcheck" && ctx.Err() == nil && errors.As(err, &exit) &&
				bytes.Contains(exit.Stderr, []byte("no gateway at http://127.0.0.1:")) {
				return nil, errMagpieOffline
			}
			return nil, errors.New("Magpie 命令失败或超时")
		}
		return output, nil
	}
	return bridge
}

func recoverMagpieBridge(executable, statePath string) *magpieBridge {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil
	}
	proxyURL := string(data)
	address, err := netip.ParseAddrPort(strings.TrimPrefix(proxyURL, "socks5://"))
	if err != nil || address.Port() == 0 || address.Addr().String() != "127.0.0.1" || proxyURL != "socks5://"+address.String() {
		return nil
	}
	return newMagpieBridge(executable, statePath, proxyURL)
}

func (bridge *magpieBridge) startTrayIfNeeded() error {
	if bridge.trayTried {
		return nil
	}
	bridge.trayTried = true
	if !filepath.IsAbs(bridge.executable) {
		return errors.New("Magpie 命令路径无效")
	}
	ctx, cancel := context.WithTimeout(context.Background(), magpieTimeout)
	defer cancel()
	_, err := bridge.run(ctx, "healthcheck")
	if err == nil {
		return nil
	}
	if !errors.Is(err, errMagpieOffline) {
		return errors.New("无法确认 Magpie 网关状态，已跳过启动")
	}
	return bridge.launch(bridge.executable)
}

func (bridge *magpieBridge) runCommand(ctx context.Context, args ...string) ([]byte, error) {
	commandCtx, cancel := context.WithTimeout(ctx, magpieTimeout)
	defer cancel()
	return bridge.run(commandCtx, args...)
}

func (bridge *magpieBridge) proxy(ctx context.Context) (string, error) {
	data, err := bridge.runCommand(ctx, "settings", "get", "proxy", "--json")
	if err != nil {
		return "", errors.New("读取 Magpie 代理失败或超时")
	}
	var value *string
	if json.Unmarshal(data, &value) != nil || value == nil {
		return "", errors.New("Magpie 返回的代理格式无效")
	}
	return *value, nil
}

func (bridge *magpieBridge) claim() error {
	file, err := os.OpenFile(bridge.statePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("无法创建 Magpie 接管记录")
	}
	_, err = file.WriteString(bridge.proxyURL)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err != nil || closeErr != nil {
		_ = os.Remove(bridge.statePath)
		return errors.New("无法保存 Magpie 接管记录")
	}
	return nil
}

func (bridge *magpieBridge) release() error {
	if err := os.Remove(bridge.statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("无法清除 Magpie 接管记录")
	}
	return nil
}

func (bridge *magpieBridge) sync(ready bool) (string, error) {
	return bridge.syncContext(context.Background(), ready)
}

func (bridge *magpieBridge) restoreOnExit() (string, error) {
	var lastStatus string
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(250 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), magpieRestoreTimeout)
		lastStatus, lastErr = bridge.syncContext(ctx, false)
		cancel()
		if lastErr == nil {
			return lastStatus, nil
		}
	}
	return lastStatus, lastErr
}

func (bridge *magpieBridge) syncContext(ctx context.Context, ready bool) (string, error) {
	const manualStatus = "已保留用户更改的 Magpie 代理"
	if bridge.manual {
		return manualStatus, nil
	}
	address, err := netip.ParseAddrPort(strings.TrimPrefix(bridge.proxyURL, "socks5://"))
	if err != nil || !address.Addr().IsLoopback() || address.Port() == 0 || !strings.HasPrefix(bridge.proxyURL, "socks5://") || !filepath.IsAbs(bridge.executable) {
		return "Magpie 未接入", errors.New("Magpie 本地代理或命令路径无效")
	}
	data, err := os.ReadFile(bridge.statePath)
	owned := err == nil
	if (owned && string(data) != bridge.proxyURL) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return "Magpie 保留原设置", errors.New("Magpie 接管记录不匹配或无法读取")
	}
	if !ready && !owned {
		return "Magpie 未由本程序接管", nil
	}
	current, err := bridge.proxy(ctx)
	if err != nil {
		return "Magpie 代理状态未知", err
	}
	if owned && current != bridge.proxyURL {
		bridge.manual = true
		return manualStatus, bridge.release()
	}
	if !ready {
		if _, err := bridge.runCommand(ctx, "settings", "reset", "proxy"); err != nil {
			return "Magpie 等待恢复", errors.New("恢复 Magpie 代理失败或超时")
		}
		current, err = bridge.proxy(ctx)
		if err != nil || current == bridge.proxyURL {
			return "Magpie 等待恢复", errors.New("尚未确认 Magpie 已恢复默认代理")
		}
		if current != "" {
			bridge.manual = true
			return manualStatus, bridge.release()
		}
		if err := bridge.release(); err != nil {
			return "Magpie 已恢复默认代理", err
		}
		return "Magpie 已恢复默认代理", nil
	}
	if current == bridge.proxyURL {
		return magpieProxyReady, nil
	}
	if current != "" {
		return "Magpie 已有其他代理，保留原设置", nil
	}
	if err := bridge.claim(); err != nil {
		return "Magpie 保留原设置", err
	}
	_, setErr := bridge.runCommand(ctx, "settings", "set", "proxy", bridge.proxyURL)
	current, err = bridge.proxy(ctx)
	if err != nil {
		return "Magpie 等待确认代理设置", err
	}
	if current != bridge.proxyURL {
		if current != "" {
			bridge.manual = true
			return manualStatus, bridge.release()
		}
		return "Magpie 未接入", errors.Join(errors.New("设置 Magpie 代理失败"), bridge.release())
	}
	if setErr != nil {
		return "Magpie 代理已变更，等待复核", errors.New("Magpie 设置命令异常退出")
	}
	return magpieProxyReady, nil
}
