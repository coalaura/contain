package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const installTimeout = 20 * time.Minute

func installAlpine(ctx context.Context, machine *MachineConfig, modloop, marker string, output io.Writer) error {
	address, cleanup, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanup()

	cmdline := "console=hvc0 rdinit=/contain-install.sh"

	args, err := machineArgs(machine, address, cmdline, false, 12)
	if err != nil {
		return err
	}

	exportDirectory := filepath.Join(filepath.Dir(machine.disk), "boot")

	err = os.Mkdir(exportDirectory, 0700)
	if err != nil {
		return err
	}

	args = append(args, "--pcie-root-port", "rc0:export", "--virtio-fs", "pcie_port=export:contain_export,"+exportDirectory)
	args = append(args, "--pcie-root-port", "rc0:net", "--virtio-net", "pcie_port=net:consomme")
	args = append(args, "--pcie-root-port", "rc0:modloop", "--virtio-blk", "file:"+modloop+",ro,pcie_port=modloop,serial=contain-modloop")

	status, err := runMaintenanceVM(ctx, address, args, marker, installTimeout, output)
	if err != nil {
		return fmt.Errorf("run Alpine installer: %w", err)
	}

	if status != 0 {
		return fmt.Errorf("installer exited with status %d", status)
	}

	return nil
}
