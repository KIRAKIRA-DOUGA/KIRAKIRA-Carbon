// SPDX-License-Identifier: AGPL-3.0-only

//go:build windows

package main

import (
	"os"
	"syscall"
)

// os.Interrupt covers CTRL_C_EVENT and CTRL_BREAK_EVENT on Windows.
var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}
