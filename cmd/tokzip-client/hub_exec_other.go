//go:build !windows

package main

import (
	"errors"
	"os/exec"
)

func hideHubWindow(command *exec.Cmd) {}

func launchMagpieTray(executable string) error {
	return errors.New("仅 Windows 支持启动 Magpie 托盘")
}
