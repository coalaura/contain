package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	"github.com/coalaura/contain/internal/image"
)

const installTimeout = 20 * time.Minute

func installAlpine(ctx context.Context, machine *appconfig.Machine, modloop, marker string, output io.Writer) error {
	address, cleanup, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanup()

	identity, err := image.SystemUUID(machine.Disk)
	if err != nil {
		return err
	}

	boot := machineBoot{cmdline: uartConsole + " rdinit=/contain-install.sh", systemUUID: identity}

	exportDirectory := filepath.Join(filepath.Dir(machine.Disk), "boot")

	args, err := maintenanceArgs(machine, address, boot, exportDirectory, modloop)
	if err != nil {
		return err
	}

	err = os.Mkdir(exportDirectory, 0700)
	if err != nil {
		return err
	}

	status, err := runMaintenanceVM(ctx, address, args, marker, installTimeout, output)
	if err != nil {
		return fmt.Errorf("run Alpine installer: %w", err)
	}

	if status != 0 {
		return fmt.Errorf("installer exited with status %d", status)
	}

	return nil
}
