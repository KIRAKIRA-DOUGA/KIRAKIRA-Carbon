//go:build !windows

package acceptance

import (
	"os"
	"syscall"
)

func workerSysProcAttr() *syscall.SysProcAttr {
	return nil
}

// sendShutdownSignal sends SIGTERM, like Python's process.terminate().
func sendShutdownSignal(process *os.Process) error {
	return process.Signal(syscall.SIGTERM)
}
