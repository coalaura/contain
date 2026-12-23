package network

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// Winsock otherwise permits wildcard and specific bindings to overlap across sessions.
const exclusiveAddressUse = ^windows.SO_REUSEADDR

func init() {
	publishListen.Control = exclusivePublishSocket
}

func exclusivePublishSocket(_, _ string, socket syscall.RawConn) error {
	var optionErr error

	err := socket.Control(func(descriptor uintptr) {
		optionErr = windows.SetsockoptInt(windows.Handle(descriptor), windows.SOL_SOCKET, exclusiveAddressUse, 1)
	})

	if err != nil {
		return err
	}

	return optionErr
}
