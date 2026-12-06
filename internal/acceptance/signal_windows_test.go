//go:build windows

package acceptance

import (
	"os"
	"syscall"
)

var procGenerateConsoleCtrlEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")

const ctrlBreakEvent = 1

// workerSysProcAttr starts the worker in its own process group so that a
// CTRL_BREAK can be delivered to it alone.
func workerSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// sendShutdownSignal delivers CTRL_BREAK_EVENT to the worker's process group,
// like Python's process.send_signal(signal.CTRL_BREAK_EVENT).
func sendShutdownSignal(process *os.Process) error {
	ok, _, err := procGenerateConsoleCtrlEvent.Call(ctrlBreakEvent, uintptr(process.Pid))
	if ok == 0 {
		return err
	}
	return nil
}
