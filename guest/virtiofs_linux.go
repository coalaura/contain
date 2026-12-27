package main

import (
	"bytes"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Probe first so an already discovered device needs no socket. Bind events
// are hints shared by all sessions; only the caller's tag lookup is decisive.
func waitForVirtioFS(ready func() bool) {
	if ready() {
		return
	}

	var events *os.File

	deadline := time.Now().Add(deviceDiscoveryTimeout)

	socket, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_KOBJECT_UEVENT)
	if err == nil {
		events = os.NewFile(uintptr(socket), "virtiofs-uevents")
		defer events.Close()

		err = unix.Bind(socket, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1})
	}

	// Recheck after subscribing to cover a bind racing the initial probe.
	// Keep the old retry window for unavailable or dropped notifications.
	var message [4096]byte

	for !ready() && time.Now().Before(deadline) {
		if err != nil {
			time.Sleep(100 * time.Millisecond)

			continue
		}

		until := time.Now().Add(100 * time.Millisecond)
		err = events.SetReadDeadline(until)

		for err == nil && time.Now().Before(until) {
			count, readErr := events.Read(message[:])
			if readErr != nil {
				if !os.IsTimeout(readErr) {
					err = readErr
				}

				break
			}

			if bytes.HasPrefix(message[:count], []byte("bind@")) && bytes.Contains(message[:count], []byte("\x00SUBSYSTEM=virtio\x00")) {
				break
			}
		}
	}
}
