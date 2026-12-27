package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/vmrpc"
)

const sessionPortCount = sessionwire.SessionPorts

type vmSockets struct {
	rpc      string
	console  string
	health   string
	resize   string
	sessions string
	network  string
	fuse     string
}

type bootstrapShare struct {
	tag       string
	directory string
}

func (share *bootstrapShare) cleanup() error {
	if share.directory == "" {
		return nil
	}

	err := os.RemoveAll(share.directory)
	if err == nil {
		share.directory = ""
	}

	return err
}

// The guest has already unmounted the share and removed its PCI function.
func (share *bootstrapShare) release(ctx context.Context, client *vmrpc.Client) error {
	err := client.CallContext(ctx, "RemovePcieDevice", vmrpc.String(1, share.tag))
	if err != nil {
		return fmt.Errorf("remove %s device: %w", share.tag, err)
	}

	return share.cleanup()
}

func newVMSockets(service *network.Service, temporary bool) (vmSockets, error) {
	directory := service.SocketDirectory()

	sockets := vmSockets{
		rpc:     filepath.Join(directory, "rpc"),
		console: filepath.Join(directory, "tty"),
		health:  filepath.Join(directory, "log"),
		resize:  filepath.Join(directory, "sz"),
		network: service.Path(),
	}

	if !temporary {
		sockets.sessions = filepath.Join(directory, "ctl")
	}

	if config.Machine.Filesystem == "fuse" {
		sockets.fuse = service.PortPath(sessionwire.FusePort)
	}

	var gateway string

	if config.Machine.Network.Mode != "closed" {
		// Persistent sessions allocate fresh uint32 ports throughout the VM lifetime.
		port := uint32(math.MaxUint32)

		if temporary {
			port = sessionwire.NetworkPort
		}

		gateway = service.PortPath(port)
	}

	err := pathutil.ValidateSocketPaths(sockets.rpc, sockets.console, sockets.health, sockets.resize, sockets.sessions, sockets.network, sockets.fuse, gateway)
	return sockets, err
}

func vmConfig(guest machineBoot, sockets vmSockets, bootstrap []*bootstrapShare, mounts []mount.Mount, temporary bool) []byte {
	root := vmrpc.Message(vmrpc.String(1, "rc0"), vmrpc.Number(4, 255), vmrpc.Number(5, 64<<20), vmrpc.Number(6, 1<<30))
	disk := vmrpc.Bytes(1, vmrpc.String(1, config.Machine.Disk))

	if temporary {
		// MemoryDiffDisk wraps the read-only lower DiskBackend.
		disk = vmrpc.Bytes(3, vmrpc.Bytes(1, disk))

		// Preserve the defaults added by OpenVMM's Linux direct boot CLI.
		guest.cmdline = "panic=-1 debug " + guest.cmdline
	}

	if guest.legacyBlock {
		root = append(root, rpcPort("disk", 1, vmrpc.Bytes(1, disk))...)
	} else {
		namespace := vmrpc.Message(vmrpc.Number(1, 1), vmrpc.Bytes(2, disk))
		controller := vmrpc.Message(vmrpc.String(1, "disk"), vmrpc.Bytes(2, namespace))
		root = append(root, rpcPCIePort("disk", vmrpc.Bytes(2, controller))...)
	}

	// Console order defines the guest's hvc0/hvc1 device assignment.
	root = append(root, rpcPort("console", 5, vmrpc.Bytes(1, vmrpc.Bytes(1, vmrpc.String(1, sockets.console))))...)

	if !temporary {
		root = append(root, rpcPort("sessions", 5, vmrpc.Bytes(1, vmrpc.Bytes(1, vmrpc.String(1, sockets.sessions))))...)
	}

	root = append(root, rpcPort("vsock", 4, vmrpc.String(1, sockets.network))...)

	for _, share := range bootstrap {
		root = append(root, rpcHotplugPort(share.tag)...)
	}

	if config.Machine.Filesystem == "virtiofs" {
		if temporary {
			for index := range mounts {
				share := &mounts[index]
				root = append(root, rpcPort("fs"+strconv.Itoa(index), 7, rpcShare(share.Tag, share.HostPath, share.Readonly))...)
			}
		} else {
			// Each root port gets one bus starting at 1. Disk, both consoles,
			// vsock and any bootstrap shares precede the session ports.
			imageOwner.firstBus = 5 + len(bootstrap)

			for index := range sessionPortCount {
				root = append(root, rpcHotplugPort("session"+strconv.Itoa(index))...)
			}
		}
	}

	serial := vmrpc.Message(vmrpc.Bytes(3, vmrpc.String(2, sockets.health)), vmrpc.Bytes(3, vmrpc.Message(vmrpc.Number(1, 1), vmrpc.String(2, sockets.resize))))
	boot := vmrpc.Message(vmrpc.String(1, config.Machine.Kernel), vmrpc.String(2, config.Machine.Initrd), vmrpc.String(3, guest.cmdline))
	bios := vmrpc.Message(vmrpc.String(1, firmwareVendor), vmrpc.String(2, firmwareVersion), vmrpc.String(3, firmwareDate), vmrpc.Bytes(4, vmrpc.Number(1, 1)))
	system := vmrpc.Message(vmrpc.String(1, firmwareVendor), vmrpc.String(2, systemProduct), vmrpc.String(3, firmwareVersion), vmrpc.String(4, systemSerial), vmrpc.String(5, systemSKU), vmrpc.String(6, systemProduct), vmrpc.String(7, guest.systemUUID))

	// Match CLI Linux direct boot without --hv: disable_vmbus and disable_hv.
	unenlightened := vmrpc.Message(vmrpc.Number(16, 1), vmrpc.Number(17, 1))

	return vmrpc.Message(vmrpc.Bytes(1, vmrpc.Number(1, uint64(config.Machine.Memory)*1024)), vmrpc.Bytes(2, vmrpc.Number(1, uint64(config.Machine.Processors))), vmrpc.Bytes(4, serial), vmrpc.Bytes(5, boot), vmrpc.Bytes(11, vmrpc.Bytes(1, root)), vmrpc.Bytes(12, vmrpc.Number(1, 3)), vmrpc.Bytes(13, vmrpc.Message(vmrpc.Bytes(1, bios), vmrpc.Bytes(2, system))), unenlightened)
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
