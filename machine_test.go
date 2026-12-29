package main

import (
	"testing"

	appconfig "github.com/coalaura/contain/internal/config"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/sessionwire"
)

func TestMachineLayout(t *testing.T) {
	machine := appconfig.Machine{Memory: 3, Processors: 2, Initrd: "base"}
	mounts := make([]mount.Mount, 2)
	options := []bool{false, true}
	filesystems := []string{"fuse", "virtiofs"}

	for _, filesystem := range filesystems {
		machine.Filesystem = filesystem

		for _, temporary := range options {
			for _, block := range options {
				for _, console := range options {
					boot := machineBoot{legacyBlock: block, legacyConsole: console}
					layout := resolveMachine(&machine, boot, vmSockets{}, mounts, temporary)
					checkLayout(t, &layout, filesystem, temporary, console)
				}
			}
		}
	}
}

func checkLayout(t *testing.T, layout *machineLayout, filesystem string, temporary, console bool) {
	t.Helper()

	if layout.memoryMiB != 3072 || layout.processors != 2 || layout.boot.initrd != "base" {
		t.Fatal("machine resources or initramfs changed during resolution")
	}

	var (
		shares int
		ports  int
		bus    int
	)

	if filesystem == "virtiofs" {
		if temporary {
			shares = 2
		} else {
			ports = sessionwire.SessionPorts
			bus = 3

			if console {
				bus++
			}
		}
	}

	_, first := vmConfig(layout)
	if len(layout.shares) != shares || layout.sessionPorts != ports || first != bus {
		t.Fatalf("%s temporary=%t legacyConsole=%t: shares/ports/first bus = %d/%d/%d, want %d/%d/%d", filesystem, temporary, console, len(layout.shares), layout.sessionPorts, first, shares, ports, bus)
	}
}
