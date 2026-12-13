//go:build windows

package memory

import (
	"syscall"
	"unsafe"
)

type MEMORYSTATUSEX struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

var globalMemoryStatusEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// Available returns the system's estimate of available physical RAM in GiB.
func Available() (uint64, error) {
	err := globalMemoryStatusEx.Find()
	if err != nil {
		return 0, err
	}

	var s MEMORYSTATUSEX

	s.length = uint32(unsafe.Sizeof(s))

	ok, _, err := globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&s)))
	if ok == 0 {
		return 0, err
	}

	return s.totalPhys >> 30, nil
}
