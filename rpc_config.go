package main

import (
	"strconv"

	"github.com/coalaura/contain/internal/vmrpc"
)

type pciRoot struct {
	data  []byte
	ports int
}

// Each root port gets one secondary bus, starting at bus 1.
func (root *pciRoot) add(port []byte) int {
	root.data = append(root.data, port...)
	root.ports++

	return root.ports
}

func vmConfig(layout *machineLayout) ([]byte, int) {
	root := pciRoot{data: vmrpc.Message(vmrpc.String(1, pcieRootName), vmrpc.Number(4, pcieLastBus), vmrpc.Number(5, pcieLowMMIO), vmrpc.Number(6, pcieHighMMIO))}
	disk := vmrpc.Bytes(1, vmrpc.String(1, layout.disk))

	if layout.temporary {
		// MemoryDiffDisk wraps the read-only lower DiskBackend.
		disk = vmrpc.Bytes(3, vmrpc.Bytes(1, disk))
	}

	if layout.boot.legacyBlock {
		root.add(rpcPort(diskPort, 1, vmrpc.Bytes(1, disk)))
	} else {
		namespace := vmrpc.Message(vmrpc.Number(1, diskNamespace), vmrpc.Bytes(2, disk))
		controller := vmrpc.Message(vmrpc.String(1, diskPort), vmrpc.Bytes(2, namespace))

		root.add(rpcPCIePort(diskPort, vmrpc.Bytes(2, controller)))
	}

	sockets := &layout.sockets
	serial := rpcSerial(resizePort, sockets.resize)

	if layout.boot.legacyConsole {
		// SerialRelay.connect is field 2, unlike SerialConfig.Config.connect.
		relay := vmrpc.Message(vmrpc.String(1, sockets.console), vmrpc.Number(2, 1))
		root.add(rpcPort("console", 5, vmrpc.Bytes(1, vmrpc.Bytes(1, relay))))
	} else {
		serial = append(serial, rpcSerial(consolePort, sockets.console)...)
	}

	root.add(rpcPort("vsock", 4, vmrpc.String(1, sockets.network)))

	for index := range layout.shares {
		share := &layout.shares[index]
		root.add(rpcPort("fs"+strconv.Itoa(index), 7, rpcShare(share.Tag, share.HostPath, share.Readonly)))
	}

	if layout.gpu {
		root.add(rpcPort("gpu", 11, nil))
	}

	var firstBus int

	for index := range layout.sessionPorts {
		bus := root.add(rpcHotplugPort("session" + strconv.Itoa(index)))

		if index == 0 {
			firstBus = bus
		}
	}

	boot := vmrpc.Message(vmrpc.String(1, layout.kernel), vmrpc.String(2, layout.boot.initrd), vmrpc.String(3, layout.boot.cmdline))
	release := vmrpc.Message(vmrpc.Number(1, firmwareMajor), vmrpc.Number(2, firmwareMinor))
	bios := vmrpc.Message(vmrpc.String(1, firmwareVendor), vmrpc.String(2, firmwareVersion), vmrpc.String(3, firmwareDate), vmrpc.Bytes(4, release))
	// OpenVMM rejects empty strings. Leave serial (4) and SKU (5) unset.
	system := vmrpc.Message(vmrpc.String(1, firmwareVendor), vmrpc.String(2, systemProduct), vmrpc.String(3, firmwareVersion), vmrpc.String(6, systemFamily), vmrpc.String(7, layout.boot.systemUUID))

	// Match CLI Linux direct boot without --hv: disable_vmbus and disable_hv.
	unenlightened := vmrpc.Message(vmrpc.Number(16, 1), vmrpc.Number(17, 1))
	memory := vmrpc.Bytes(1, vmrpc.Number(1, layout.memoryMiB))
	processors := vmrpc.Bytes(2, vmrpc.Number(1, layout.processors))
	firmware := vmrpc.Bytes(13, vmrpc.Message(vmrpc.Bytes(1, bios), vmrpc.Bytes(2, system)))

	return vmrpc.Message(memory, processors, vmrpc.Bytes(4, serial), vmrpc.Bytes(5, boot), vmrpc.Bytes(11, vmrpc.Bytes(1, root.data)), vmrpc.Bytes(12, vmrpc.Number(1, 3)), firmware, unenlightened), firstBus
}

func rpcSerial(index uint64, path string) []byte {
	port := vmrpc.Message(vmrpc.Number(1, index), vmrpc.String(2, path))

	// Only the boot console is preconnected. COM2 still listens for the
	// resize and shutdown channel that Contain opens before bootstrap.
	if index == consolePort {
		port = append(port, vmrpc.Number(3, 1)...)
	}

	return vmrpc.Bytes(3, port)
}

func rpcHotplugPort(name string) []byte {
	return vmrpc.Bytes(11, vmrpc.Message(vmrpc.String(1, name), vmrpc.Number(2, 1)))
}

func rpcAddShare(port, tag, directory string, readonly bool) []byte {
	device := vmrpc.Bytes(1, vmrpc.Bytes(7, rpcShare(tag, directory, readonly)))

	return vmrpc.Message(vmrpc.String(1, port), vmrpc.Bytes(2, device))
}

func rpcPort(name string, kind int, device []byte) []byte {
	return rpcPCIePort(name, vmrpc.Bytes(1, vmrpc.Bytes(kind, device)))
}

func rpcPCIePort(name string, device []byte) []byte {
	return vmrpc.Bytes(11, vmrpc.Message(vmrpc.String(1, name), vmrpc.Bytes(3, vmrpc.Bytes(1, device))))
}

func rpcShare(tag, directory string, readonly bool) []byte {
	options := ""

	if readonly {
		options = "ro"
	}

	return vmrpc.Message(vmrpc.String(1, tag), vmrpc.String(2, directory), vmrpc.String(3, options))
}
