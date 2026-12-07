//go:build !unix

package cache

import (
	"errors"
	"os"
)

func diskSpace(path string) (avail, total uint64, err error) {
	return 0, 0, errors.ErrUnsupported
}

func tryLockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func unlockFile(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}
