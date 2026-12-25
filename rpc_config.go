package main

import (
	"fmt"
	"strconv"

	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/vmrpc"
)

const sessionPortCount = 24

func persistentVMConfig(guest machineBoot, consolePath, healthPath, resizePath, sessionsPath, helperPath, snapshotPath, networkPath string) ([]byte, error) {
	systemUUID, err := image.SystemUUID(config.Machine.Disk)
	if err != nil {
		return nil, fmt.Errorf("load system UUID: %w", err)
	}

	root := vmrpc.Message(vmrpc.String(1, "rc0"), vmrpc.Number(4, 255), vmrpc.Number(5, 64<<20), vmrpc.Number(6, 1<<30))
	disk := vmrpc.Bytes(1, vmrpc.String(1, config.Machine.Disk))

	if guest.legacyBlock {
		root = append(root, rpcPort("disk", 1, vmrpc.Bytes(1, disk))...)
	} else {
		namespace := vmrpc.Message(vmrpc.Number(1, 1), vmrpc.Bytes(2, disk))
		controller := vmrpc.Message(vmrpc.String(1, "disk"), vmrpc.Bytes(2, namespace))
		root = append(root, rpcPCIePort("disk", vmrpc.Bytes(2, controller))...)
	}

	// Console order defines the guest's hvc0/hvc1 device assignment.
	root = append(root, rpcPort("console", 5, vmrpc.Bytes(1, vmrpc.Bytes(1, vmrpc.String(1, consolePath))))...)
	root = append(root, rpcPort("sessions", 5, vmrpc.Bytes(1, vmrpc.Bytes(1, vmrpc.String(1, sessionsPath))))...)
	root = append(root, rpcPort("guest", 7, rpcShare("contain_guest", helperPath, true))...)
	root = append(root, rpcPort("vsock", 4, vmrpc.String(1, networkPath))...)

	if snapshotPath != "" {
		root = append(root, rpcPort("snapshots", 7, rpcShare("contain_snapshots", snapshotPath, true))...)
	}

	if config.Machine.Filesystem == "virtiofs" {
		for index := range sessionPortCount {
			root = append(root, vmrpc.Bytes(11, vmrpc.Message(vmrpc.String(1, "session"+strconv.Itoa(index)), vmrpc.Number(2, 1)))...)
		}
	}

	serial := vmrpc.Message(vmrpc.Bytes(3, vmrpc.String(2, healthPath)), vmrpc.Bytes(3, vmrpc.Message(vmrpc.Number(1, 1), vmrpc.String(2, resizePath))))
	boot := vmrpc.Message(vmrpc.String(1, config.Machine.Kernel), vmrpc.String(2, config.Machine.Initrd), vmrpc.String(3, guest.cmdline))
	bios := vmrpc.Message(vmrpc.String(1, firmwareVendor), vmrpc.String(2, firmwareVersion), vmrpc.String(3, firmwareDate), vmrpc.Bytes(4, vmrpc.Number(1, 1)))
	system := vmrpc.Message(vmrpc.String(1, firmwareVendor), vmrpc.String(2, systemProduct), vmrpc.String(3, firmwareVersion), vmrpc.String(4, systemSerial), vmrpc.String(5, systemSKU), vmrpc.String(6, systemProduct), vmrpc.String(7, systemUUID))

	// Match CLI Linux direct boot without --hv: disable_vmbus and disable_hv.
	unenlightened := vmrpc.Message(vmrpc.Number(16, 1), vmrpc.Number(17, 1))

	return vmrpc.Message(vmrpc.Bytes(1, vmrpc.Number(1, uint64(config.Machine.Memory)*1024)), vmrpc.Bytes(2, vmrpc.Number(1, uint64(config.Machine.Processors))), vmrpc.Bytes(4, serial), vmrpc.Bytes(5, boot), vmrpc.Bytes(11, vmrpc.Bytes(1, root)), vmrpc.Bytes(12, vmrpc.Number(1, 3)), vmrpc.Bytes(13, vmrpc.Message(vmrpc.Bytes(1, bios), vmrpc.Bytes(2, system))), unenlightened), nil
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
