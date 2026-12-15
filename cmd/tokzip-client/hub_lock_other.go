//go:build !windows && !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package main

import (
	"errors"
	"io"
	"os"
)

func lockHub(path string) (io.Closer, error) {
	return nil, &os.PathError{Op: "lock hub", Path: path + ".lock", Err: errors.ErrUnsupported}
}
