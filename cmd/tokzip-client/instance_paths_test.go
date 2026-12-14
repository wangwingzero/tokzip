package main

import (
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadConfigUTF8BOM(test *testing.T) {
	const valid = `{"override_path":"实例/mode.override"}`
	for _, sample := range []struct {
		name, contents string
		wantOK         bool
	}{
		{"plain", valid, true},
		{"PowerShell UTF-8", "\ufeff" + valid + "\r\n", true},
		{"duplicate BOM", "\ufeff\ufeff" + valid, false},
		{"misplaced BOM", " \ufeff" + valid, false},
		{"null", "\ufeffnull", false},
		{"broken JSON", "\ufeff{", false},
		{"BOM only", "\ufeff", false},
	} {
		test.Run(sample.name, func(test *testing.T) {
			path := filepath.Join(test.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(sample.contents), 0600); err != nil {
				test.Fatal(err)
			}
			cfg, err := readConfig(path, true)
			if (err == nil) != sample.wantOK {
				test.Fatalf("readConfig success = %t, want %t, error: %v", err == nil, sample.wantOK, err)
			}
			if sample.wantOK && cfg.OverridePath != "实例/mode.override" {
				test.Errorf("unexpected override_path: %q", cfg.OverridePath)
			}
		})
	}
}

func TestInstancePathPriority(test *testing.T) {
	root := test.TempDir()
	test.Setenv("LOCALAPPDATA", root)
	instance := filepath.Join(root, "instance")
	legacy := filepath.Join(root, "tokzip")
	for _, directory := range []string{instance, legacy} {
		if err := os.Mkdir(directory, 0700); err != nil {
			test.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "config.json"), []byte(`{}`), 0600); err != nil {
			test.Fatal(err)
		}
	}
	customConfig := filepath.Join(root, "custom.json")
	data, err := json.Marshal(Config{CertDir: "configured-certs", OverridePath: "configured-mode"})
	if err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(customConfig, data, 0600); err != nil {
		test.Fatal(err)
	}
	for _, sample := range []struct {
		name                  string
		args                  []string
		certs, override, logs string
	}{
		{"legacy", nil, filepath.Join(legacy, "certs"), "", filepath.Join(legacy, "client.log")},
		{"instance", []string{"-data-dir", instance}, filepath.Join(instance, "certs"), filepath.Join(instance, "mode.override"), filepath.Join(instance, "tokzip-client.log")},
		{"config wins", []string{"-config", customConfig, "-data-dir", instance}, "configured-certs", "configured-mode", filepath.Join(instance, "tokzip-client.log")},
		{"flags win", []string{"-data-dir", instance, "-config", customConfig, "-cert-dir", "other-certs", "-override-path", "other-mode", "-log", "-"}, "other-certs", "other-mode", "-"},
		{"explicit empty log", []string{"-data-dir", instance, "-log="}, filepath.Join(instance, "certs"), filepath.Join(instance, "mode.override"), ""},
	} {
		test.Run(sample.name, func(test *testing.T) {
			flags := flag.NewFlagSet("tokzip-client", flag.ContinueOnError)
			paths := bindInstancePaths(flags)
			if err := flags.Parse(sample.args); err != nil {
				test.Fatal(err)
			}
			cfg, err := paths.loadConfig(flags, false)
			if err != nil {
				test.Fatal(err)
			}
			if cfg.CertDir != sample.certs || cfg.OverridePath != sample.override || paths.logPath != sample.logs {
				test.Errorf("unexpected certs=%q override=%q logs=%q", cfg.CertDir, cfg.OverridePath, paths.logPath)
			}
		})
	}
}

func TestInstanceCACommands(test *testing.T) {
	if os.Getenv("TOKZIP_INSTANCE_PATHS_TEST") == "1" {
		os.Args = append([]string{"tokzip-client"}, flag.Args()...)
		main()
		return
	}
	root := test.TempDir()
	instance := filepath.Join(root, "separate instance")
	if err := os.Mkdir(instance, 0700); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instance, "config.json"), []byte(`{"target_domains":["instance.example.test"]}`), 0600); err != nil {
		test.Fatal(err)
	}
	run := func(action string) (string, error) {
		command := exec.Command(os.Args[0], "-test.run=^TestInstanceCACommands$", "--", "-data-dir", instance, action)
		command.Env = append(os.Environ(), "LOCALAPPDATA="+root, "TOKZIP_INSTANCE_PATHS_TEST=1")
		output, err := command.CombinedOutput()
		return string(output), err
	}
	certDir := filepath.Join(instance, "certs")
	if output, err := run("-verify-ca"); err == nil || !strings.Contains(output, certDir) {
		test.Errorf("verify did not use the empty instance cert directory: %v, %s", err, output)
	}
	if output, err := run("-gen-ca"); err != nil || !strings.Contains(output, "instance.example.test") {
		test.Fatalf("generation did not use the instance configuration: %v, %s", err, output)
	}
	for _, name := range []string{"ca.cer", "ca.key"} {
		if _, err := os.Stat(filepath.Join(certDir, name)); err != nil {
			test.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "tokzip")); !os.IsNotExist(err) {
		test.Errorf("unexpected access to default data directory: %v", err)
	}
}
