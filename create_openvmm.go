package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
)

const installTimeout = 20 * time.Minute

func installAlpine(ctx context.Context, machine *appconfig.Machine, modloop, marker string, output io.Writer) error {
	address, cleanup, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanup()

	args, err := machineArgs(machine, address, machineBoot{cmdline: "console=hvc0 rdinit=/contain-install.sh"}, false, 10)
	if err != nil {
		return err
	}

	exportDirectory := filepath.Join(filepath.Dir(machine.Disk), "boot")

	err = os.Mkdir(exportDirectory, 0700)
	if err != nil {
		return err
	}

	args = append(args, "--pcie-root-port", "rc0:export", "--virtio-fs", "pcie_port=export:contain_export,"+exportDirectory)
	args = append(args, "--pcie-root-port", "rc0:net", "--virtio-net", "pcie_port=net:consomme")
	args = append(args, "--disk", "file:"+modloop+",ro,on=disk,nsid=2")

	status, err := runMaintenanceVM(ctx, address, args, marker, installTimeout, output)
	if err != nil {
		return fmt.Errorf("run Alpine installer: %w", err)
	}

	if status != 0 {
		return fmt.Errorf("installer exited with status %d", status)
	}

	return nil
}
