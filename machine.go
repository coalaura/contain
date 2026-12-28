package main

import (
	"fmt"
	"math"
	"path/filepath"

	appconfig "github.com/coalaura/contain/internal/config"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionwire"
)

const (
	firmwareVendor  = "OEM"
	firmwareVersion = "1.0"
	firmwareDate    = "01/01/2024"
	systemProduct   = "W420"
	systemFamily    = "Workstation"
	uartConsole     = "console=ttyS0,115200"
)

type machineBoot struct {
	cmdline       string
	systemUUID    string
	initrd        string
	legacyBlock   bool
	legacyConsole bool
}

type vmSockets struct {
	rpc       string
	console   string
	health    string
	resize    string
	sessions  string
	network   string
	fuse      string
	bootstrap string
}

type machineLayout struct {
	boot         machineBoot
	sockets      vmSockets
	kernel       string
	disk         string
	memoryMiB    uint64
	processors   uint64
	temporary    bool
	shares       []mount.Mount
	sessionPorts int
}

func guestBoot(machine *appconfig.Machine) (machineBoot, error) {
	features, err := image.InspectBoot(machine.Initrd)
	if err != nil {
		return machineBoot{}, fmt.Errorf("inspect initramfs %q: %w", machine.Initrd, err)
	}

	boot := machineBoot{legacyBlock: !features.NVMe, legacyConsole: !features.UART}
	root := "/dev/nvme0n1"

	// Avoid sending every kernel message through the emulated UART during boot.
	console := uartConsole + " loglevel=5"

	if boot.legacyBlock {
		root = "/dev/vda"
	}

	if boot.legacyConsole {
		console = "console=hvc0"
	}

	// Type 1 PCI configuration avoids probing ECAM for every hotplug port.
	boot.cmdline = "root=" + root + " rootflags=rw " + console + " pci=nommconf rdinit=/contain-start"

	return boot, nil
}

func newVMSockets(service *network.Service, temporary bool) (vmSockets, error) {
	directory := service.SocketDirectory()
	sockets := vmSockets{
		rpc:       filepath.Join(directory, "rpc"),
		console:   filepath.Join(directory, "tty"),
		health:    service.PortPath(sessionwire.HealthPort),
		resize:    filepath.Join(directory, "sz"),
		network:   service.Path(),
		bootstrap: service.PortPath(sessionwire.BootstrapPort),
	}

	if !temporary {
		sockets.sessions = service.PortPath(sessionwire.BrokerPort)
	}

	if config.Machine.Filesystem == "fuse" {
		sockets.fuse = service.PortPath(sessionwire.FusePort)
	}

	var gateway string

	if config.Machine.Network.Mode != "closed" {
		port := uint32(math.MaxUint32)

		if temporary {
			port = sessionwire.NetworkPort
		}

		gateway = service.PortPath(port)
	}

	err := pathutil.ValidateSocketPaths(sockets.rpc, sockets.console, sockets.health, sockets.resize, sockets.sessions, sockets.network, sockets.fuse, sockets.bootstrap, gateway)
	return sockets, err
}

func resolveMachine(machine *appconfig.Machine, boot machineBoot, sockets vmSockets, mounts []mount.Mount, temporary bool) machineLayout {
	layout := machineLayout{
		boot:       boot,
		sockets:    sockets,
		kernel:     machine.Kernel,
		disk:       machine.Disk,
		memoryMiB:  uint64(machine.Memory) * 1024,
		processors: uint64(machine.Processors),
		temporary:  temporary,
	}

	if temporary {
		layout.boot.cmdline = "panic=-1 debug " + boot.cmdline
	}

	if machine.Filesystem == "virtiofs" {
		if temporary {
			layout.shares = mounts
		} else {
			layout.sessionPorts = sessionwire.SessionPorts
		}
	}

	return layout
}
