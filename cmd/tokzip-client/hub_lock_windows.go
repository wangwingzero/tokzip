//go:build windows

package main

import (
	"io"
	"os"
	"syscall"
)

func lockHub(path string) (io.Closer, error) {
	lockPath := path + ".lock"
	name, err := syscall.UTF16PtrFromString(lockPath)
	if err != nil {
		return nil, &os.PathError{Op: "lock hub", Path: lockPath, Err: err}
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "lock hub", Path: lockPath, Err: err}
	}
	return os.NewFile(uintptr(handle), lockPath), nil
}
