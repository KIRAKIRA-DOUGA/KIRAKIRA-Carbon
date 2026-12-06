// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var scratchName = regexp.MustCompile(`^(?:job|source)-[a-z0-9_]{8}$`)

// openWorkspace creates and exclusively locks root, then removes scratch directories left by a crash.
func openWorkspace(root string) (func(), error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(root, ".carbon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lock); err != nil {
		_ = lock.Close()
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	for _, entry := range entries {
		if scratchName.MatchString(entry.Name()) && entry.Type()&fs.ModeSymlink == 0 && entry.IsDir() {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				_ = lock.Close()
				return nil, err
			}
		}
	}
	return func() { _ = lock.Close() }, nil
}

const scratchAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789_"

// makeScratch creates root/<prefix><8 random chars>, matching scratchName.
func makeScratch(root, prefix string) (string, error) {
	for range 100 {
		name := prefix + randomSuffix(8)
		path := filepath.Join(root, name)
		err := os.Mkdir(path, 0o700)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("could not create scratch directory")
}

// DiskBudget enforces the free-space reserve and the output size limit.
type DiskBudget struct {
	output    string
	maxOutput int64
	reserve   int64
	nextCheck time.Time
}

func newDiskBudget(output string, maxOutput, reserve int64) *DiskBudget {
	return &DiskBudget{output: output, maxOutput: maxOutput, reserve: reserve}
}

func saturatingAdd(values ...int64) int64 {
	var total int64
	for _, value := range values {
		if total > (1<<63-1)-value {
			return 1<<63 - 1
		}
		total += value
	}
	return total
}

func (d *DiskBudget) preflight(sourceSize int64) error {
	free, err := freeBytes(d.output)
	if err != nil {
		return err
	}
	if free < saturatingAdd(sourceSize, d.maxOutput, d.reserve) {
		return failure("disk_space", true)
	}
	return nil
}

func (d *DiskBudget) check(force bool) error {
	now := time.Now()
	if !force && now.Before(d.nextCheck) {
		return nil
	}
	d.nextCheck = now.Add(500 * time.Millisecond)
	free, err := freeBytes(d.output)
	if err != nil {
		return err
	}
	if free < d.reserve {
		return failure("disk_space", true)
	}
	entries, err := os.ReadDir(d.output)
	if err != nil {
		return err
	}
	var total int64
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			// FFmpeg renames temporary files while encoding.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		total += info.Size()
		if total > d.maxOutput {
			return failure("output_too_large", false)
		}
	}
	return nil
}
