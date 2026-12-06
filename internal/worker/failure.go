// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// JobFailure is reported to Rosales as a failed result.
type JobFailure struct {
	Code      string
	Retryable bool
	// Detail is a non-secret diagnostic (for example the storage HTTP status and error code) that is
	// logged but not reported to Rosales.
	Detail string
}

func (f *JobFailure) Error() string {
	if f.Detail != "" {
		return f.Code + ": " + f.Detail
	}
	return f.Code
}

func failure(code string, retryable bool) error { return &JobFailure{Code: code, Retryable: retryable} }

// LeaseLost means Rosales no longer recognizes this lease.
type LeaseLost struct{}

func (LeaseLost) Error() string { return "lease lost" }

// Stopping means the process received a shutdown signal.
type Stopping struct{}

func (Stopping) Error() string { return "stopping" }

// localFailure maps a local I/O error to a retryable job failure.
func localFailure(err error) *JobFailure {
	if isNoSpace(err) {
		return &JobFailure{Code: "disk_space", Retryable: true}
	}
	return &JobFailure{Code: "local_io", Retryable: true}
}

func isNoSpace(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return noSpaceErrno(errno)
}

// ErrorCode returns the log code for err: an explicit code when present, otherwise its type name.
func ErrorCode(err error) string { return errorCode(err) }

func errorCode(err error) string {
	var job *JobFailure
	if errors.As(err, &job) {
		return job.Code
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	switch {
	case errors.As(err, new(LeaseLost)):
		return "LeaseLost"
	case errors.As(err, new(Stopping)):
		return "Stopping"
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		if errors.Is(err, os.ErrNotExist) {
			return "FileNotFoundError"
		}
		return "OSError"
	}
	name := fmt.Sprintf("%T", err)
	for index := len(name) - 1; index >= 0; index-- {
		if name[index] == '.' {
			return name[index+1:]
		}
	}
	return name
}
