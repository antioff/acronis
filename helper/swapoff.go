package main

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

func sysSwapoff(path *byte) { unix.Syscall(unix.SYS_SWAPOFF, uintptr(unsafe.Pointer(path)), 0, 0) }
