package main

import (
	"syscall"
	"unsafe"
)

// ownsWindow reports whether Windows has opened a console window only for this
// program, as it does after a double click. The window closes with the program.
func ownsWindow() bool {
	var ids [2]uint32
	list := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	n, _, _ := list.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids))) //nolint:gosec // Windows writes at most len(ids) numbers
	return n == 1
}
