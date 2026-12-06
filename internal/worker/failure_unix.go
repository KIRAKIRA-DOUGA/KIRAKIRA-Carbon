// SPDX-License-Identifier: AGPL-3.0-only

//go:build !windows

package worker

import "syscall"

func noSpaceErrno(errno syscall.Errno) bool {
	return errno == syscall.ENOSPC || errno == syscall.EDQUOT
}
