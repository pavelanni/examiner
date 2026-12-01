package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func publishPrepFile(source, target string) error {
	err := unix.RenamexNp(source, target, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) {
		return os.Link(source, target)
	}
	return err
}
