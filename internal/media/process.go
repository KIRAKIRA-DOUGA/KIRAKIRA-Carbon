// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// Error kinds reported by the media pipeline.
type (
	// InvalidVideo means the source cannot be decoded or encoded.
	InvalidVideo struct{ msg string }
	// VideoDurationLimit means the source is longer than the configured limit.
	VideoDurationLimit struct{ msg string }
	// ProcessingTimeout means encoding exceeded its own deadline.
	ProcessingTimeout struct{ msg string }
	// InvalidOutput means FFmpeg produced missing or malformed DASH output.
	InvalidOutput struct{ msg string }
)

func (e *InvalidVideo) Error() string       { return e.msg }
func (e *VideoDurationLimit) Error() string { return e.msg }
func (e *ProcessingTimeout) Error() string  { return e.msg }
func (e *InvalidOutput) Error() string      { return e.msg }

func invalidVideo(msg string) error  { return &InvalidVideo{msg} }
func invalidOutput(msg string) error { return &InvalidOutput{msg} }

// Check is polled during long operations; a non-nil error aborts the work.
type Check func() error

// NoCheck never interrupts.
func NoCheck() error { return nil }

const (
	maxProbeOutput = 8 * 1024 * 1024
	maxDiagnostics = 1024 * 1024
)

// mediaEnv passes only what media tools need so input metadata stays out of logs.
func mediaEnv() []string {
	path, ok := os.LookupEnv("PATH")
	if !ok {
		path = "/usr/bin:/bin"
	}
	env := []string{"PATH=" + path}
	if runtime.GOOS == "windows" {
		// Windows side-by-side assemblies need SystemRoot during process creation.
		env = append(env, "SystemRoot="+os.Getenv("SystemRoot"))
	}
	return env
}

func readLimited(file *os.File, limit int64) ([]byte, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

func spool(dir string) (*os.File, func(), error) {
	file, err := os.CreateTemp(dir, "tmp")
	if err != nil {
		return nil, nil, err
	}
	name := file.Name()
	if runtime.GOOS != "windows" {
		// Unlink at once so the spool never counts as visible output.
		_ = os.Remove(name)
	}
	return file, func() {
		_ = file.Close()
		_ = os.Remove(name)
	}, nil
}

func fileSize(file *os.File) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// runMedia runs a media tool, polling check, and returns its exit code, stdout and stderr.
// A negative exit code means the process was terminated by a signal.
func runMedia(args []string, cwd string, check Check, captureOutput bool) (int, []byte, []byte, error) {
	output, closeOutput, err := spool(cwd)
	if err != nil {
		return 0, nil, nil, err
	}
	defer closeOutput()
	errs, closeErrs, err := spool(cwd)
	if err != nil {
		return 0, nil, nil, err
	}
	defer closeErrs()

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = cwd
	cmd.Env = mediaEnv()
	cmd.Stdin = nil
	if captureOutput {
		cmd.Stdout = output
	}
	cmd.Stderr = errs
	if err := cmd.Start(); err != nil {
		return 0, nil, nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	finished := false
	defer func() {
		if !finished {
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	var waitErr error
loop:
	for {
		if err := check(); err != nil {
			return 0, nil, nil, err
		}
		if size, err := fileSize(output); err != nil {
			return 0, nil, nil, err
		} else if size > maxProbeOutput {
			return 0, nil, nil, invalidVideo("probe output exceeds limit")
		}
		if size, err := fileSize(errs); err != nil {
			return 0, nil, nil, err
		} else if size > maxDiagnostics {
			return 0, nil, nil, invalidVideo("media diagnostics exceed limit")
		}
		select {
		case waitErr = <-done:
			finished = true
			break loop
		case <-ticker.C:
		}
	}
	if err := check(); err != nil {
		return 0, nil, nil, err
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return 0, nil, nil, waitErr
	}
	code := cmd.ProcessState.ExitCode()
	stdout, err := readLimited(output, maxProbeOutput)
	if err != nil {
		return 0, nil, nil, err
	}
	stderr, err := readLimited(errs, maxDiagnostics)
	if err != nil {
		return 0, nil, nil, err
	}
	return code, stdout, stderr, nil
}
