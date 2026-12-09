//go:build windows

package main

import "syscall"

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess      = kernel32.NewProc("OpenProcess")
	procSetPriorityClass = kernel32.NewProc("SetPriorityClass")
	procCloseHandle      = kernel32.NewProc("CloseHandle")
)

const (
	processSetInformation    = 0x0200
	idlePriorityClass        = 0x00000040
	belowNormalPriorityClass = 0x00004000
)

// setProcessPriority lowers ffmpeg below the interactive desktop so an encode
// does not make the machine unusable. Failures are ignored: priority is a
// comfort setting, not a correctness requirement.
func setProcessPriority(pid int, priority string) {
	var class uintptr
	switch priority {
	case "idle":
		class = idlePriorityClass
	case "below":
		class = belowNormalPriorityClass
	default:
		return
	}
	h, _, _ := procOpenProcess.Call(processSetInformation, 0, uintptr(pid))
	if h == 0 {
		return
	}
	defer procCloseHandle.Call(h)
	procSetPriorityClass.Call(h, class)
}
