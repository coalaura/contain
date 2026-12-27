package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

// AddPcieDevice already signals when the device is present. Take over just
// the dedicated session ports so pciehp cannot rediscover a detached device
// during its delayed link check. Leave unsupported ports on native hotplug.
func claimSessionBuses(first int) [256]bool {
	var manual [256]bool

	if first == 0 || first+sessionwire.SessionPorts > len(manual) {
		return manual
	}

	for bus := first; bus < first+sessionwire.SessionPorts; bus++ {
		port, err := os.Readlink(fmt.Sprintf("/sys/class/pci_bus/0000:%02x/device", bus))
		if err != nil {
			continue
		}

		service := filepath.Base(port) + ":pcie004"
		err = os.WriteFile("/sys/bus/pci_express/drivers/pciehp/unbind", []byte(service), 0200)
		manual[bus] = err == nil
	}

	return manual
}

// Probe first so an already discovered device needs no socket. Bind events
// are hints shared by all sessions; only the caller's tag lookup is decisive.
func waitForVirtioFS(bus int, ready func() bool) {
	if ready() {
		return
	}

	var events *os.File

	deadline := time.Now().Add(deviceDiscoveryTimeout)

	if bus > 0 {
		path := fmt.Sprintf("/sys/class/pci_bus/0000:%02x/rescan", bus)
		_ = os.WriteFile(path, []byte("1\n"), 0200)
	}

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
