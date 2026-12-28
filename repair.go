package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	imagecreate "github.com/coalaura/contain/internal/create"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/urfave/cli/v3"
)

const repairTimeout = 24 * time.Hour

func repair(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	if runtime.GOARCH != "amd64" {
		return errors.New("repair currently requires an amd64 host")
	}

	name := command.String("image")

	err := image.ValidateName(name)
	if err != nil {
		return err
	}

	paths, err = appconfig.ResolvePaths()
	if err != nil {
		return err
	}

	directory := filepath.Join(paths.ImagesDirectory, name)

	lock, err := image.Lock(directory)
	if err != nil {
		return err
	}

	defer lock.Close()

	disk := filepath.Join(directory, "disk.raw")

	info, err := os.Stat(disk)
	if err != nil {
		return fmt.Errorf("image %q disk: %w", name, err)
	}

	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("image %q disk must be a nonempty regular file", name)
	}

	staging, err := os.MkdirTemp(paths.ImagesDirectory, ".repair-*")
	if err != nil {
		return err
	}

	defer os.RemoveAll(staging)

	logConfig := sessionlog.Config{MaxSizeMiB: sessionlog.DefaultMaxSizeMiB}
	sessionID := sessionlog.NewID()

	output, err := sessionlog.New(paths.LogsDirectory, "contain-repair-"+sessionID+".log", logConfig.MaxBytes())
	if err != nil {
		return fmt.Errorf("create repair log: %w", err)
	}

	log.Subf("Repair log: %s\n", output.Name())
	log.Subf("Disk: %s\n", disk)

	yes := command.Bool("yes")

	status, err := repairDisk(ctx, staging, disk, yes, output)
	if err == nil {
		err = repairStatusError(status, yes)
	}

	if err != nil {
		fmt.Fprintln(output, err)
	}

	closeErr := output.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		return fmt.Errorf("repair image %q (log: %s): %w", name, output.Name(), err)
	}

	if status == 0 {
		log.Successf("Image %q filesystem is clean.\n", name)
	} else {
		log.Successf("Image %q filesystem repaired (e2fsck status %d).\n", name, status)
	}

	log.Subln("Filesystem repair does not free space used by files or repair application databases.")
	log.Subf("Run with: contain --image %s\n", name)

	return nil
}

func repairDisk(ctx context.Context, directory, disk string, yes bool, output io.Writer) (int, error) {
	machine := appconfig.Default().Machine

	machine.Disk = disk
	machine.Kernel = filepath.Join(directory, "netboot-kernel")
	machine.Initrd = filepath.Join(directory, "netboot-initramfs")

	modloop := filepath.Join(directory, "netboot-modloop")

	repository, err := downloadAlpine(ctx, &machine, modloop)
	if err != nil {
		return 0, err
	}

	marker := "__CONTAIN_REPAIR_" + rand.Text() + ":"

	err = imagecreate.AppendRepair(machine.Initrd, repository, marker, yes)
	if err != nil {
		return 0, fmt.Errorf("prepare recovery initramfs: %w", err)
	}

	address, cleanup, err := consoleAddress()
	if err != nil {
		return 0, err
	}

	defer cleanup()

	boot := machineBoot{cmdline: uartConsole + " rdinit=/contain-repair.sh", systemUUID: image.RecoveryUUID(disk)}

	args, err := machineArgs(&machine, address, boot, 4)
	if err != nil {
		return 0, err
	}

	args = append(args, "--pcie-root-port", "rc0:net", "--virtio-net", "pcie_port=net:consomme")

	if yes {
		log.Subln("Answering yes to all e2fsck repairs.")
	} else {
		log.Subln("Applying safe e2fsck repairs only.")
	}

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Step("Checking and repairing the offline filesystem in OpenVMM...")

	return runMaintenanceVM(ctx, address, args, marker, repairTimeout, output)
}

func repairStatusError(status int, yes bool) error {
	if status >= 0 && status <= 3 {
		// e2fsck uses bits 1 (corrected) and 2 (reboot required) for success.
		// The target was never mounted and its next boot is a fresh VM.
		return nil
	}

	switch {
	case status == 255:
		return errors.New("recovery environment failed before e2fsck completed; see the repair log")
	case status&8 != 0:
		return fmt.Errorf("e2fsck encountered an operational error (status %d); see the repair log", status)
	case status&16 != 0:
		return fmt.Errorf("e2fsck reported a usage error (status %d)", status)
	case status&32 != 0:
		return fmt.Errorf("e2fsck was canceled (status %d)", status)
	case status&128 != 0:
		return fmt.Errorf("e2fsck reported a shared-library error (status %d)", status)
	case status&4 != 0:
		if !yes {
			return fmt.Errorf("filesystem errors remain (e2fsck status %d); review the repair log and rerun repair with --yes to allow repairs requiring confirmation", status)
		}

		return fmt.Errorf("filesystem errors remain despite --yes (e2fsck status %d); see the repair log", status)
	default:
		return fmt.Errorf("e2fsck failed with unexpected status %d; see the repair log", status)
	}
}
