//go:build !windows

package netdetect

import "os/exec"

func hideCmdWindow(cmd *exec.Cmd) {}
