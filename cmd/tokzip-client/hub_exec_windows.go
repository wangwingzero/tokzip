package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

func hideHubWindow(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func launchMagpieTray(executable string) error {
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return errors.New("无法检查 Magpie 进程，已跳过启动")
	}
	defer syscall.CloseHandle(snapshot)
	var process syscall.ProcessEntry32
	process.Size = uint32(unsafe.Sizeof(process))
	for err = syscall.Process32First(snapshot, &process); err == nil; err = syscall.Process32Next(snapshot, &process) {
		if strings.EqualFold(syscall.UTF16ToString(process.ExeFile[:]), "magpie.exe") {
			return nil
		}
	}
	if !errors.Is(err, syscall.ERROR_NO_MORE_FILES) {
		return errors.New("无法确认 Magpie 是否已在运行，已跳过启动")
	}
	directory := filepath.Dir(executable)
	command := exec.Command(filepath.Join(directory, "magpie.exe"), "tray")
	command.Dir = directory
	hideHubWindow(command)
	if err := command.Start(); err != nil {
		return errors.New("Magpie 托盘启动失败")
	}
	return command.Process.Release()
}
