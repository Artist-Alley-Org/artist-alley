// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build linux

package helper

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

// CheckInput reports whether f is exactly the parent's input: a regular
// file opened read-only, with that device, inode and size. The parent
// checks the access mode too; this is the helper's own check of the
// descriptor it actually received.
func CheckInput(f *os.File, want formatid.InputIdentity) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if err := readOnly(f); err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("no stat")
	}
	if uint64(st.Dev) != want.Dev || st.Ino != want.Ino || fi.Size() != want.Size {
		return errors.New("not the file the parent passed")
	}
	return nil
}

// readOnly requires f's open file description to be read-only
// (fcntl F_GETFL, O_ACCMODE).
func readOnly(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var mode uintptr
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		var fl uintptr
		fl, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
		mode = fl & syscall.O_ACCMODE
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	if mode != syscall.O_RDONLY {
		return errors.New("not opened read-only")
	}
	return nil
}

// maxOpenFiles leaves room for the Go runtime's own descriptors and the
// input; the helper opens nothing else.
const maxOpenFiles = 32

// setLimits bounds this process before it loads anything. The kernel
// enforces them: RLIMIT_CPU sends SIGXCPU at the soft limit and SIGKILL
// at the hard one, RLIMIT_AS refuses allocations past it (siegfried then
// falls back from mmap to reading), RLIMIT_FSIZE 0 refuses any file
// write.
func setLimits(cpuSeconds int, memoryBytes int64) error {
	return limit(cpuSeconds, memoryBytes, true)
}

// setLimitsExceptAS is for tests under the race detector only.
func setLimitsExceptAS(cpuSeconds int, memoryBytes int64) error {
	return limit(cpuSeconds, memoryBytes, false)
}

func limit(cpuSeconds int, memoryBytes int64, addressSpace bool) error {
	set := []struct {
		name     string
		res      int
		cur, max uint64
	}{
		{"RLIMIT_CORE", syscall.RLIMIT_CORE, 0, 0},
		{"RLIMIT_FSIZE", syscall.RLIMIT_FSIZE, 0, 0},
		{"RLIMIT_NOFILE", syscall.RLIMIT_NOFILE, maxOpenFiles, maxOpenFiles},
		{"RLIMIT_CPU", syscall.RLIMIT_CPU, uint64(cpuSeconds), uint64(cpuSeconds) + 1},
		{"RLIMIT_AS", syscall.RLIMIT_AS, uint64(memoryBytes), uint64(memoryBytes)},
	}
	for _, l := range set {
		if l.res == syscall.RLIMIT_AS && !addressSpace {
			continue
		}
		if err := syscall.Setrlimit(l.res, &syscall.Rlimit{Cur: l.cur, Max: l.max}); err != nil {
			return fmt.Errorf("%s: %w", l.name, err)
		}
	}
	return nil
}
