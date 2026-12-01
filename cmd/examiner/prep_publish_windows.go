package main

import "golang.org/x/sys/windows"

func publishPrepFile(source, target string) error {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	// MoveFile fails when the target already exists, including on FAT volumes.
	return windows.MoveFile(from, to)
}
