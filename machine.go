package main

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"

	appconfig "github.com/coalaura/contain/internal/config"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionwire"
)

const (
	firmwareVendor = "OEM"
	firmwareMajor  = 1
	firmwareMinor  = 0
	firmwareDate   = "01/01/2024"
	systemProduct  = "W420"
	systemFamily   = "Workstation"
	uartConsole    = "console=ttyS0,115200"
	pcieRootName   = "rc0"
	pcieLastBus    = 255
	pcieLowMMIO    = 64 << 20
	pcieHighMMIO   = 1 << 30
	diskPort       = "disk"
	diskNamespace  = 1
	consolePort    = 0
	resizePort     = 1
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
	gpu          bool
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

var (
	firmwareVersion = strconv.Itoa(firmwareMajor) + "." + strconv.Itoa(firmwareMinor)
	pcieRootArgs    = pcieRootName + ",end_bus=" + strconv.Itoa(pcieLastBus) + ",low_mmio=" + strconv.Itoa(pcieLowMMIO) + ",high_mmio=" + strconv.Itoa(pcieHighMMIO)
)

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
	boot.cmdline = "root=" + root + " rootflags=rw " + console + " pci=nommconf"

	// Only modern session images stage initdc in /run before switch_root.
	if !boot.legacyConsole {
		boot.cmdline += " init=/run/initdc"
	}

	return boot, nil
}

func newVMSockets(machine *appconfig.Machine, service *network.Service, temporary bool) (vmSockets, error) {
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

	if machine.Filesystem == "fuse" {
		sockets.fuse = service.PortPath(sessionwire.FusePort)
	}

	var gateway string

	if machine.Network.Mode != "closed" {
		port := uint32(math.MaxUint32)

		if temporary {
			port = sessionwire.NetworkPort
		}

		gateway = service.PortPath(port)
	}

	err := pathutil.ValidateSocketPaths(sockets.rpc, sockets.console, sockets.health, sockets.resize, sockets.sessions, sockets.network, sockets.fuse, sockets.bootstrap, gateway)
	return sockets, err
}

func baseMachine(machine *appconfig.Machine, boot machineBoot) machineLayout {
	if boot.initrd == "" {
		boot.initrd = machine.Initrd
	}

	return machineLayout{
		boot:       boot,
		kernel:     machine.Kernel,
		disk:       machine.Disk,
		memoryMiB:  uint64(machine.Memory) * 1024,
		processors: uint64(machine.Processors),
	}
}

func resolveMachine(machine *appconfig.Machine, boot machineBoot, sockets vmSockets, mounts []mount.Mount, temporary bool) machineLayout {
	layout := baseMachine(machine, boot)
	layout.sockets = sockets
	layout.temporary = temporary
	layout.gpu = machine.GPU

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
