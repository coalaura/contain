package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/diskfs/go-diskfs/filesystem/ext4/crc"
)

func warnDiskUsage(output io.Writer) {
	threshold := config.Machine.DiskWarningPercent
	if threshold == 0 {
		return
	}

	percent, err := imageDiskUsage(config.Machine.disk)
	if err != nil {
		fmt.Fprintf(output, "Could not check image disk usage: %v\n", err)

		return
	}

	if percent < threshold {
		return
	}

	image := filepath.Base(config.Machine.directory)

	log.Warnf("Image %q disk %d%% full.\n", image, percent)
	fmt.Fprintf(output, "Image %q disk %d%% full.\n", image, percent)
}

func imageDiskUsage(path string) (int, error) {
	disk, err := os.Open(path)
	if err != nil {
		return 0, err
	}

	defer disk.Close()

	info, err := disk.Stat()
	if err != nil {
		return 0, err
	}

	if !info.Mode().IsRegular() {
		return 0, errors.New("image disk is not a regular file")
	}

	return readImageDiskUsage(disk, info.Size())
}

func readImageDiskUsage(disk io.ReaderAt, size int64) (int, error) {
	var superblock [1024]byte

	_, err := disk.ReadAt(superblock[:], 1024)
	if err != nil {
		return 0, fmt.Errorf("read ext4 superblock: %w", err)
	}

	order := binary.LittleEndian

	magic := order.Uint16(superblock[56:])
	blockShift := order.Uint32(superblock[24:])
	state := order.Uint16(superblock[58:])
	features := order.Uint32(superblock[96:])

	if magic != 0xef53 || blockShift > 6 {
		return 0, errors.New("invalid ext4 superblock")
	}

	if state != 1 || features&0x4 != 0 {
		return 0, errors.New("ext4 filesystem is not cleanly unmounted")
	}

	if order.Uint32(superblock[100:])&0x400 != 0 {
		checksum := crc.CRC32c(^uint32(0), superblock[:1020])
		if superblock[373] != 1 || checksum != order.Uint32(superblock[1020:]) {
			return 0, errors.New("invalid ext4 superblock checksum")
		}
	}

	blocks := uint64(order.Uint32(superblock[4:]))
	freeBlocks := uint64(order.Uint32(superblock[12:]))

	if features&0x80 != 0 {
		blocks |= uint64(order.Uint32(superblock[336:])) << 32
		freeBlocks |= uint64(order.Uint32(superblock[344:])) << 32
	}

	if size <= 0 || blocks == 0 || blocks > uint64(size)>>(10+blockShift) || freeBlocks > blocks {
		return 0, errors.New("invalid ext4 block counts")
	}

	// Bounding the block count by the file size also keeps this multiplication safe.
	return int((blocks - freeBlocks) * 100 / blocks), nil
}
