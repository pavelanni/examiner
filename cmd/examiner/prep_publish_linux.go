package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// RENAME_NOREPLACE also works on removable filesystems without hard links.
func publishPrepFile(source, target string) error {
	err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
		return os.Link(source, target)
	}
	return err
}
