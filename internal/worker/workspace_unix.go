// SPDX-License-Identifier: AGPL-3.0-only

//go:build !windows

package worker

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

func freeBytes(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	free := stat.Bavail * uint64(stat.Bsize)
	if free > 1<<63-1 {
		return 1<<63 - 1, nil
	}
	return int64(free), nil
}
