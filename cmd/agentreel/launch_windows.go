//go:build windows

package main

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// launchedFromExplorer reports whether the program was started by double-clicking it (its parent
// process is Windows Explorer) rather than from a terminal. A double-clicked console program
// gets a window that closes the moment it exits, so we keep it open long enough to read.
func launchedFromExplorer() bool {
	return strings.EqualFold(parentProcessName(), "explorer.exe")
}

func parentProcessName() string {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return ""
	}
	defer syscall.CloseHandle(snap)

	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	procs := map[uint32]syscall.ProcessEntry32{}
	for err = syscall.Process32First(snap, &pe); err == nil; err = syscall.Process32Next(snap, &pe) {
		procs[pe.ProcessID] = pe
	}
	me, ok := procs[uint32(os.Getpid())]
	if !ok {
		return ""
	}
	parent, ok := procs[me.ParentProcessID]
	if !ok {
		return ""
	}
	return syscall.UTF16ToString(parent.ExeFile[:])
}
