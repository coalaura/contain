package image

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/diskfs/go-diskfs/filesystem/ext4/crc"
)

func DiskUsage(path string) (int, error) {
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

	if size <= 0 || blocks == 0 || blocks > uint64(size)>>(10+blockShift) {
		return 0, errors.New("invalid ext4 block counts")
	}

	dataBlocks, err := Ext4DataBlocks(&superblock, blocks, freeBlocks)
	if err != nil {
		return 0, err
	}

	// Bounding the block count by the file size also keeps this multiplication safe.
	return int((dataBlocks - freeBlocks) * 100 / dataBlocks), nil
}

// Ext4DataBlocks matches statfs f_blocks. Without recorded overhead the
// kernel computes it at mount time, so offline callers cannot use the raw size.
func Ext4DataBlocks(superblock *[1024]byte, blocks, freeBlocks uint64) (uint64, error) {
	order := binary.LittleEndian

	overhead := uint64(order.Uint32(superblock[0x248:]))
	if overhead == 0 {
		return 0, errors.New("filesystem overhead is not recorded")
	}

	// With bigalloc, s_overhead_clusters counts clusters larger than one block.
	if order.Uint32(superblock[100:])&0x200 != 0 {
		blockShift := order.Uint32(superblock[24:])
		clusterShift := order.Uint32(superblock[28:])

		if clusterShift < blockShift || clusterShift-blockShift > 31 {
			return 0, errors.New("invalid ext4 cluster size")
		}

		overhead <<= clusterShift - blockShift
	}

	if overhead >= blocks || freeBlocks > blocks-overhead {
		return 0, errors.New("invalid ext4 block counts")
	}

	return blocks - overhead, nil
}
