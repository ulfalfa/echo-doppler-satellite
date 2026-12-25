//go:build !linux

package main

import "os"

// shrinkPipe does nothing where the pipe size cannot be set.
func shrinkPipe(*os.File) error { return nil }
