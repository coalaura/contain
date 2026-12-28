package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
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

const resizeTimeout = 24 * time.Hour

func resize(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	if runtime.GOARCH != "amd64" {
		return errors.New("resize currently requires an amd64 host")
	}

	name := command.String("image")

	err := image.ValidateName(name)
	if err != nil {
		return err
	}

	size, err := imagecreate.ParseDiskSize(command.String("size"))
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

	staging, err := os.MkdirTemp(paths.ImagesDirectory, ".resize-*")
	if err != nil {
		return err
	}

	defer os.RemoveAll(staging)

	logConfig := sessionlog.Config{MaxSizeMiB: sessionlog.DefaultMaxSizeMiB}
	sessionID := sessionlog.NewID()

	output, err := sessionlog.New(paths.LogsDirectory, "contain-resize-"+sessionID+".log", logConfig.MaxBytes())
	if err != nil {
		return fmt.Errorf("create resize log: %w", err)
	}

	log.Subf("Resize log: %s\n", output.Name())
	log.Subf("Disk: %s\n", disk)
	log.Subf("Size: %s -> %s\n", image.FormatSize(info.Size()), image.FormatSize(size))

	fmt.Fprintf(output, "Resizing %s from %d to %d bytes\n", disk, info.Size(), size)

	err = resizeDisk(ctx, staging, disk, info.Size(), size, output)
	if err != nil {
		fmt.Fprintln(output, err)
	}

	closeErr := output.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		return fmt.Errorf("resize image %q (log: %s): %w", name, output.Name(), err)
	}

	log.Successf("Image %q resized to %s.\n", name, image.FormatSize(size))
	log.Subf("Run with: contain --image %s\n", name)

	return nil
}

func resizeDisk(ctx context.Context, directory, disk string, previousSize, size int64, output io.Writer) error {
	machine := appconfig.Default().Machine

	machine.Disk = disk
	machine.Kernel = filepath.Join(directory, "netboot-kernel")
	machine.Initrd = filepath.Join(directory, "netboot-initramfs")

	modloop := filepath.Join(directory, "netboot-modloop")

	repository, err := downloadAlpine(ctx, &machine, modloop)
	if err != nil {
		return err
	}

	marker := "__CONTAIN_RESIZE_" + rand.Text() + ":"

	err = imagecreate.AppendResize(machine.Initrd, repository, marker, size)
	if err != nil {
		return fmt.Errorf("prepare recovery initramfs: %w", err)
	}

	address, cleanup, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanup()

	boot := machineBoot{cmdline: uartConsole + " rdinit=/contain-resize.sh", systemUUID: image.RecoveryUUID(disk)}

	args, err := machineArgs(&machine, address, boot, 4)
	if err != nil {
		return err
	}

	args = append(args, "--pcie-root-port", "rc0:net", "--virtio-net", "pcie_port=net:consomme")

	err = ctx.Err()
	if err != nil {
		return err
	}

	if size > previousSize {
		// Never roll this back on failure: the filesystem may already have grown.
		err = resizeDiskFile(disk, size)
		if err != nil {
			return err
		}
	}

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Step("Checking and resizing the offline filesystem in OpenVMM...")

	// Run even at the current file size so an interrupted growth can be retried.
	status, err := runMaintenanceVM(ctx, address, args, marker, resizeTimeout, output)
	if err != nil {
		return err
	}

	if status != 0 {
		return fmt.Errorf("recovery filesystem check or resize failed (status %d); see the resize log", status)
	}

	err = ctx.Err()
	if err != nil {
		return err
	}

	if size < previousSize {
		// The VM has confirmed success and shut down before the backing file shrinks.
		return resizeDiskFile(disk, size)
	}

	return nil
}

func resizeDiskFile(path string, size int64) error {
	disk, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}

	defer disk.Close()

	info, err := disk.Stat()
	if err != nil {
		return err
	}

	if size < info.Size() {
		err = validateResizeBounds(disk, size)
		if err != nil {
			return fmt.Errorf("refuse to truncate disk: %w", err)
		}
	}

	err = disk.Truncate(size)
	if err != nil {
		return fmt.Errorf("resize disk file: %w", err)
	}

	err = disk.Sync()
	if err != nil {
		return fmt.Errorf("sync resized disk: %w", err)
	}

	return disk.Close()
}

func validateResizeBounds(disk io.ReaderAt, size int64) error {
	var superblock [1024]byte

	_, err := disk.ReadAt(superblock[:], 1024)
	if err != nil {
		return fmt.Errorf("read ext4 superblock: %w", err)
	}

	magic := binary.LittleEndian.Uint16(superblock[56:])
	blockShift := binary.LittleEndian.Uint32(superblock[24:])
	state := binary.LittleEndian.Uint16(superblock[58:])
	features := binary.LittleEndian.Uint32(superblock[96:])

	if magic != 0xef53 || blockShift > 6 {
		return errors.New("invalid ext4 superblock")
	}

	if state != 1 || features&0x4 != 0 {
		return errors.New("ext4 filesystem is not cleanly unmounted")
	}

	blocks := uint64(binary.LittleEndian.Uint32(superblock[4:]))

	if features&0x80 != 0 {
		blocks |= uint64(binary.LittleEndian.Uint32(superblock[336:])) << 32
	}

	// Compare block counts rather than multiplying untrusted metadata into bytes.
	if size <= 0 || blocks == 0 || blocks > uint64(size)>>(10+blockShift) {
		return errors.New("ext4 filesystem does not fit the requested disk size")
	}

	return nil
}
