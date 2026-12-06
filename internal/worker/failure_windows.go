// SPDX-License-Identifier: AGPL-3.0-only

//go:build windows

package worker

import "syscall"

const (
	errorHandleDiskFull syscall.Errno = 39
	errorDiskFull       syscall.Errno = 112
	errorDiskQuota      syscall.Errno = 1295
)

func noSpaceErrno(errno syscall.Errno) bool {
	return errno == errorDiskFull || errno == errorHandleDiskFull || errno == errorDiskQuota ||
		errno == syscall.ENOSPC
}
