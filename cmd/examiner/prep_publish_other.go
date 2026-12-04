//go:build !linux && !windows && !darwin

package main

import "os"

func publishPrepFile(source, target string) error {
	return os.Link(source, target)
}
