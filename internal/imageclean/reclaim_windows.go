package imageclean

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func prepareReclaim(disk *os.File) error {
	var returned uint32

	return windows.DeviceIoControl(windows.Handle(disk.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &returned, nil)
}

func punchHole(disk *os.File, offset, length int64) error {
	zeroRange := windows.FileZeroDataInformation{FileOffset: offset, BeyondFinalZero: offset + length}

	var returned uint32

	return windows.DeviceIoControl(windows.Handle(disk.Fd()), windows.FSCTL_SET_ZERO_DATA, (*byte)(unsafe.Pointer(&zeroRange)), uint32(unsafe.Sizeof(zeroRange)), nil, 0, &returned, nil)
}
