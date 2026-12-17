package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testMagpieProxy = "socks5://127.0.0.1:32123"

type fakeMagpie struct {
	proxy       string
	writes      []string
	fail        string
	invalidJSON string
	health      error
	launches    int
}

func (fake *fakeMagpie) bridge(test *testing.T, path string) *magpieBridge {
	test.Helper()
	bridge := newMagpieBridge(filepath.Join(filepath.Dir(path), "magpie.com"), path, testMagpieProxy)
	bridge.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			test.Fatal("missing CLI timeout")
		}
		command := strings.Join(args, " ")
		if command == fake.fail {
			return []byte("private-output"), errors.New("private-error")
		}
		switch command {
		case "settings get proxy --json":
			if fake.invalidJSON != "" {
				return []byte(fake.invalidJSON), nil
			}
			return json.Marshal(fake.proxy)
		case "settings set proxy " + testMagpieProxy:
			data, err := os.ReadFile(path)
			if err != nil || string(data) != testMagpieProxy {
				test.Fatal("ownership must be durable before changing the proxy")
			}
			fake.proxy = testMagpieProxy
		case "settings reset proxy":
			fake.proxy = ""
		case "healthcheck":
			return nil, fake.health
		default:
			test.Fatalf("unexpected command %q", command)
		}
		fake.writes = append(fake.writes, command)
		return nil, nil
	}
	bridge.launch = func(executable string) error {
		if executable != bridge.executable {
			test.Fatal("unexpected tray executable location")
		}
		fake.launches++
		return nil
	}
	return bridge
}

func requireMagpieStatus(test *testing.T, bridge *magpieBridge, ready, attached bool) {
	test.Helper()
	status, err := bridge.sync(ready)
	if err != nil || status == "" || (status == magpieProxyReady) != attached || strings.Contains(status, "private") {
		test.Fatalf("sync(%t) = %q, %v", ready, status, err)
	}
}

func TestMagpieOwnershipSurvivesRestart(test *testing.T) {
	path := filepath.Join(test.TempDir(), "owned")
	fake := &fakeMagpie{}
	bridge := fake.bridge(test, path)
	requireMagpieStatus(test, bridge, false, false)
	requireMagpieStatus(test, bridge, true, true)
	requireMagpieStatus(test, bridge, true, true)
	if len(fake.writes) != 1 || fake.proxy != testMagpieProxy {
		test.Fatal("expected a single activation")
	}
	restarted := fake.bridge(test, path)
	requireMagpieStatus(test, restarted, true, true)
	requireMagpieStatus(test, restarted, false, false)
	requireMagpieStatus(test, restarted, false, false)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || fake.proxy != "" || len(fake.writes) != 2 {
		test.Fatal("recovered owner did not restore the proxy exactly once")
	}
	requireMagpieStatus(test, restarted, true, true)
}

func TestRecoverMagpieBridgeRequiresExactLocalTarget(test *testing.T) {
	root := test.TempDir()
	path := filepath.Join(root, "owned")
	executable := filepath.Join(root, "magpie.com")
	if recoverMagpieBridge(executable, path) != nil || recoverMagpieBridge(executable, root) != nil {
		test.Fatal("recovery without a readable ownership file")
	}
	for _, value := range []string{
		"", "direct", "socks5://127.0.0.1:", "socks5://127.0.0.1:0", "socks5://127.0.0.1:65536",
		"socks5://127.0.0.1:-1", "socks5://127.0.0.1:+123", "socks5://127.0.0.1:00001",
		"socks5://127.0.0.2:1", "socks5://localhost:1", "socks5://[::1]:1", "socks5://private@127.0.0.1:1",
		"http://127.0.0.1:1", "SOCKS5://127.0.0.1:1", " " + testMagpieProxy, testMagpieProxy + "\n",
		testMagpieProxy + "/", testMagpieProxy + "?x=y", testMagpieProxy + "#fragment",
	} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			test.Fatal(err)
		}
		if recoverMagpieBridge(executable, path) != nil {
			test.Fatalf("accepted invalid recovery marker %q", value)
		}
	}
	for _, value := range []string{"socks5://127.0.0.1:1", testMagpieProxy, "socks5://127.0.0.1:65535"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			test.Fatal(err)
		}
		bridge := recoverMagpieBridge(executable, path)
		if bridge == nil || bridge.proxyURL != value || bridge.executable != executable || bridge.statePath != path {
			test.Fatal("could not recover the exact proxy owner")
		}
		fake := &fakeMagpie{proxy: value}
		bridge.run = fake.bridge(test, path).run
		requireMagpieStatus(test, bridge, false, false)
		if len(fake.writes) != 1 || fake.writes[0] != "settings reset proxy" || fake.proxy != "" {
			test.Fatal("recovery did not restore the previous default")
		}
	}
}

func TestMagpieNeverClaimsExistingProxy(test *testing.T) {
	for _, original := range []string{"direct", "@private", "http://private.invalid", testMagpieProxy} {
		path := filepath.Join(test.TempDir(), "owned")
		fake := &fakeMagpie{proxy: original}
		bridge := fake.bridge(test, path)
		requireMagpieStatus(test, bridge, true, original == testMagpieProxy)
		requireMagpieStatus(test, bridge, false, false)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || len(fake.writes) != 0 || fake.proxy != original {
			test.Fatal("pre-existing proxy was claimed or changed")
		}
	}
}

func TestMagpieRespectsManualChanges(test *testing.T) {
	for _, replacement := range []string{"", "direct", "@private"} {
		path := filepath.Join(test.TempDir(), "owned")
		fake := &fakeMagpie{}
		bridge := fake.bridge(test, path)
		requireMagpieStatus(test, bridge, true, true)
		fake.proxy = replacement
		requireMagpieStatus(test, bridge, true, false)
		requireMagpieStatus(test, bridge, false, false)
		fake.proxy = ""
		requireMagpieStatus(test, bridge, true, false)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || len(fake.writes) != 1 {
			test.Fatal("manual changes should revoke ownership and suppress further writes")
		}
	}
}

func TestMagpieCommandFailuresAreSafe(test *testing.T) {
	for _, command := range []string{"settings get proxy --json", "settings set proxy " + testMagpieProxy, "settings reset proxy"} {
		path := filepath.Join(test.TempDir(), "owned")
		fake := &fakeMagpie{}
		bridge := fake.bridge(test, path)
		reset := command == "settings reset proxy"
		if reset {
			requireMagpieStatus(test, bridge, true, true)
		}
		fake.fail = command
		status, err := bridge.sync(!reset)
		if err == nil || strings.Contains(status+err.Error(), "private") || status == magpieProxyReady {
			test.Fatal("failed command was ignored or leaked output")
		}
		fake.fail = ""
		requireMagpieStatus(test, bridge, !reset, !reset)
		requireMagpieStatus(test, bridge, false, false)
		if fake.proxy != "" || len(fake.writes) != 2 {
			test.Fatal("failed operation did not recover")
		}
	}
}

func TestMagpieInvalidInputsFailClosed(test *testing.T) {
	for _, raw := range []string{"null", "{}", "1", "private-error", `"" ""`} {
		fake := &fakeMagpie{invalidJSON: raw}
		bridge := fake.bridge(test, filepath.Join(test.TempDir(), "owned"))
		status, err := bridge.sync(true)
		if err == nil || len(fake.writes) != 0 || strings.Contains(status+err.Error(), "private") {
			test.Fatal("invalid JSON was treated as an empty proxy or leaked")
		}
	}
	path := filepath.Join(test.TempDir(), "owned")
	if err := os.WriteFile(path, []byte("private-other-target"), 0600); err != nil {
		test.Fatal(err)
	}
	fake := &fakeMagpie{proxy: testMagpieProxy}
	bridge := fake.bridge(test, path)
	status, err := bridge.sync(false)
	if err == nil || len(fake.writes) != 0 || strings.Contains(status+err.Error(), "private") {
		test.Fatal("invalid ownership marker was trusted or leaked")
	}
}

func TestMagpieVerifiesResetBeforeReleasingOwnership(test *testing.T) {
	path := filepath.Join(test.TempDir(), "owned")
	fake := &fakeMagpie{}
	bridge := fake.bridge(test, path)
	requireMagpieStatus(test, bridge, true, true)
	run := bridge.run
	bridge.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "settings reset proxy" {
			return nil, nil
		}
		return run(ctx, args...)
	}
	if _, err := bridge.sync(false); err == nil {
		test.Fatal("silent reset failure was reported as restored")
	}
	if _, err := os.Stat(path); err != nil {
		test.Fatal("lost ownership after unconfirmed reset")
	}
	bridge.run = run
	requireMagpieStatus(test, bridge, false, false)
	if fake.proxy != "" {
		test.Fatal("retry did not restore the proxy")
	}
}

func TestMagpieFailedOwnershipWriteBlocksChanges(test *testing.T) {
	fake := &fakeMagpie{}
	bridge := fake.bridge(test, filepath.Join(test.TempDir(), "missing", "owned"))
	if _, err := bridge.sync(true); err == nil || len(fake.writes) != 0 {
		test.Fatal("activation without a recovery marker")
	}
}

func TestMagpieColdStartOnceOnlyWhenOffline(test *testing.T) {
	for _, health := range []error{nil, errMagpieOffline, errors.New("private-health-error")} {
		fake := &fakeMagpie{health: health}
		bridge := fake.bridge(test, filepath.Join(test.TempDir(), "owned"))
		requireMagpieStatus(test, bridge, true, true)
		err := bridge.startTrayIfNeeded()
		if health != nil && health != errMagpieOffline {
			if err == nil || strings.Contains(err.Error(), "private") {
				test.Fatal("unrelated CLI failure should be redacted and block launch")
			}
		} else if err != nil {
			test.Fatal(err)
		}
		fake.health = errMagpieOffline
		_ = bridge.startTrayIfNeeded()
		if (health == errMagpieOffline && fake.launches != 1) || (health != errMagpieOffline && fake.launches != 0) {
			test.Fatal("unexpected cold launch or relaunch")
		}
	}
}

func TestMagpieCommandTimeout(test *testing.T) {
	if os.Getenv("TOKZIP_TEST_MAGPIE_HANG") == "1" {
		time.Sleep(10 * time.Second)
		return
	}
	test.Setenv("TOKZIP_TEST_MAGPIE_HANG", "1")
	bridge := newMagpieBridge(os.Args[0], filepath.Join(test.TempDir(), "owned"), testMagpieProxy)
	ctx, cancel := context.WithTimeout(test.Context(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := bridge.run(ctx, "-test.run=^TestMagpieCommandTimeout$")
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		test.Fatalf("timeout did not bound CLI execution: %v", err)
	}
}

func TestMagpieRestoreOnExitRetriesTransientError(test *testing.T) {
	path := filepath.Join(test.TempDir(), "owned")
	fake := &fakeMagpie{}
	bridge := fake.bridge(test, path)
	requireMagpieStatus(test, bridge, true, true)
	run := bridge.run
	failures := 1
	bridge.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if failures > 0 {
			failures--
			return nil, errors.New("transient")
		}
		return run(ctx, args...)
	}
	status, err := bridge.restoreOnExit()
	if err != nil || fake.proxy != "" {
		test.Fatalf("restoreOnExit = %q, %v, proxy=%q", status, err, fake.proxy)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		test.Fatalf("ownership marker not removed: %v", statErr)
	}
}

func TestMagpieSyncContextCanceled(test *testing.T) {
	path := filepath.Join(test.TempDir(), "owned")
	fake := &fakeMagpie{}
	bridge := fake.bridge(test, path)
	run := bridge.run
	bridge.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return run(ctx, args...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := bridge.syncContext(ctx, true); err == nil {
		test.Fatal("expected canceled context to fail sync")
	}
}
