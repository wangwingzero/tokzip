//go:build windows || linux || darwin || dragonfly || freebsd || netbsd || openbsd

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestHubLockProcess(test *testing.T) {
	if path := os.Getenv("TOKZIP_TEST_HUB_LOCK_PATH"); path != "" {
		handle, err := lockHub(path)
		if os.Getenv("TOKZIP_TEST_HUB_LOCK_EXPECT") == "busy" {
			if err == nil {
				handle.Close()
				test.Fatal("second process acquired the same hub lock")
			}
			return
		}
		if err != nil {
			test.Fatal(err)
		}
		os.Exit(0)
	}

	directory := test.TempDir()
	path := filepath.Join(directory, "统一 Hub.json")
	runChild := func(target, expected string) {
		test.Helper()
		deadline, cancel := context.WithTimeout(test.Context(), 5*time.Second)
		defer cancel()
		command := exec.CommandContext(deadline, os.Args[0], "-test.run=^TestHubLockProcess$")
		command.Env = append(os.Environ(), "TOKZIP_TEST_HUB_LOCK_PATH="+target, "TOKZIP_TEST_HUB_LOCK_EXPECT="+expected)
		if output, err := command.CombinedOutput(); err != nil {
			test.Fatalf("expected %s for %s: %v, %s", expected, target, err, output)
		}
	}
	handle, err := lockHub(path)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { handle.Close() })
	runChild(path, "busy")
	runChild(filepath.Join(directory, "other.json"), "available")
	if err := handle.Close(); err != nil {
		test.Fatal(err)
	}
	runChild(path, "available")
	again, err := lockHub(path)
	if err != nil {
		test.Fatalf("child exit left hub locked: %v", err)
	}
	if err := again.Close(); err != nil {
		test.Fatal(err)
	}
	if info, err := os.Stat(path + ".lock"); err != nil || info.Size() != 0 {
		test.Fatalf("expected a persistent empty sidecar, got %v, %v", info, err)
	}
}

func TestHubLockMissingDirectory(test *testing.T) {
	if handle, err := lockHub(filepath.Join(test.TempDir(), "missing", "hub.json")); err == nil {
		handle.Close()
		test.Fatal("lock unexpectedly succeeded without a parent directory")
	}
}
