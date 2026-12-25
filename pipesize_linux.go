package main

import (
	"os"
	"syscall"
)

const fSetPipeSz = 1031 // F_SETPIPE_SZ

// shrinkPipe makes the pipe hold as little as the kernel allows (one page),
// so that little audio waits in it where it could no longer be changed.
func shrinkPipe(f *os.File) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), fSetPipeSz, 4096); errno != 0 {
		return errno
	}
	return nil
}
