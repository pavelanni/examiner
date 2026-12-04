package main

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func publishPrepFile(source, target string) error {
	from, err := prepMovePath(source)
	if err != nil {
		return err
	}
	to, err := prepMovePath(target)
	if err != nil {
		return err
	}
	// MoveFile fails when the target already exists, including on FAT volumes.
	return windows.MoveFile(from, to)
}

// MoveFileW needs an extended name when the absolute path exceeds MAX_PATH
// on systems with long paths disabled. Keep short paths' Win32 semantics.
func prepMovePath(path string) (*uint16, error) {
	path = filepath.FromSlash(path)
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return windows.UTF16PtrFromString(path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	wide, err := windows.UTF16FromString(abs)
	if err != nil {
		return nil, err
	}
	if len(wide) <= windows.MAX_PATH { // Includes the terminating NUL.
		return &wide[0], nil
	}
	if share, ok := strings.CutPrefix(abs, `\\`); ok {
		return windows.UTF16PtrFromString(`\\?\UNC\` + share)
	}
	return windows.UTF16PtrFromString(`\\?\` + abs)
}
