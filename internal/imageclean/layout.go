package imageclean

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"github.com/diskfs/go-diskfs/filesystem/ext4/crc"
)

const (
	blockSize            = 4096
	blocksPerGroup       = blockSize * 8
	superblockOffset     = 1024
	superblockSize       = 1024
	compatibleFeatures   = 0x23c
	incompatibleFeatures = 0x22c2
	readOnlyFeatures     = 0x46b
)

type layout struct {
	superblock     [superblockSize]byte
	blocks         uint64
	freeBlocks     uint64
	seed           uint32
	checksums      bool
	descriptorSize int
	groups         []blockGroup
	bitmaps        []byte
	backups        []uint64
}

type blockGroup struct {
	bitmap        uint64
	inodeBitmap   uint64
	inodeTable    uint64
	free          uint32
	uninitialized bool
}

func (diskLayout *layout) validateHeader(size int64, clean bool) error {
	header := diskLayout.superblock[:]
	order := binary.LittleEndian

	if order.Uint16(header[56:]) != 0xef53 || order.Uint32(header[24:]) != 2 || order.Uint32(header[20:]) != 0 || order.Uint32(header[32:]) != blocksPerGroup {
		return errors.New("cleanup requires an ext4 image with 4 KiB blocks and standard block groups")
	}

	compatible := order.Uint32(header[92:])
	incompatible := order.Uint32(header[96:])
	readOnly := order.Uint32(header[100:])

	if incompatible&4 != 0 || order.Uint32(header[232:]) != 0 {
		return errors.New("filesystem needs journal recovery; run contain repair first")
	}

	state := order.Uint16(header[58:])
	if state&2 != 0 || clean && state != 1 || !clean && state != 0 {
		return errors.New("filesystem is not cleanly unmounted; run contain repair first")
	}

	if compatible & ^uint32(compatibleFeatures) != 0 || incompatible & ^uint32(incompatibleFeatures) != 0 || readOnly & ^uint32(readOnlyFeatures) != 0 || incompatible&0x42 != 0x42 {
		return errors.New("filesystem has features unsupported by offline cleanup")
	}

	diskLayout.blocks = uint64(order.Uint32(header[4:]))
	diskLayout.freeBlocks = uint64(order.Uint32(header[12:]))
	diskLayout.descriptorSize = 32

	if incompatible&0x80 != 0 {
		diskLayout.blocks |= uint64(order.Uint32(header[336:])) << 32
		diskLayout.freeBlocks |= uint64(order.Uint32(header[344:])) << 32
		diskLayout.descriptorSize = int(order.Uint16(header[254:]))

		if diskLayout.descriptorSize != 64 {
			return errors.New("unsupported ext4 group descriptor size")
		}
	}

	if diskLayout.blocks == 0 || diskLayout.blocks > uint64(size/blockSize) || diskLayout.freeBlocks > diskLayout.blocks {
		return errors.New("invalid ext4 block counts")
	}

	diskLayout.checksums = readOnly&0x400 != 0
	diskLayout.seed = crc.CRC32c(^uint32(0), header[104:120])

	if incompatible&0x2000 != 0 {
		diskLayout.seed = order.Uint32(header[624:])
	}

	if diskLayout.checksums {
		checksum := crc.CRC32c(^uint32(0), header[:1020])
		if header[373] != 1 || checksum != order.Uint32(header[1020:]) {
			return errors.New("invalid ext4 superblock checksum; run contain repair first")
		}
	}

	return nil
}

func (diskLayout *layout) readGroups(disk *os.File) error {
	count := int((diskLayout.blocks + blocksPerGroup - 1) / blocksPerGroup)
	descriptors := make([]byte, count*diskLayout.descriptorSize)

	_, err := disk.ReadAt(descriptors, blockSize)
	if err != nil {
		return err
	}

	diskLayout.groups = make([]blockGroup, count)
	diskLayout.bitmaps = make([]byte, count*blockSize)
	diskLayout.backups = make([]uint64, 0, count)

	order := binary.LittleEndian

	var totalFree uint64

	for index := range diskLayout.groups {
		descriptor := descriptors[index*diskLayout.descriptorSize:][:diskLayout.descriptorSize]

		group := &diskLayout.groups[index]
		group.bitmap = uint64(order.Uint32(descriptor))
		group.inodeBitmap = uint64(order.Uint32(descriptor[4:]))
		group.inodeTable = uint64(order.Uint32(descriptor[8:]))
		group.free = uint32(order.Uint16(descriptor[12:]))
		group.uninitialized = order.Uint16(descriptor[18:])&2 != 0

		bitmapChecksum := uint32(order.Uint16(descriptor[24:]))

		if diskLayout.descriptorSize == 64 {
			group.bitmap |= uint64(order.Uint32(descriptor[32:])) << 32
			group.inodeBitmap |= uint64(order.Uint32(descriptor[36:])) << 32
			group.inodeTable |= uint64(order.Uint32(descriptor[40:])) << 32
			group.free |= uint32(order.Uint16(descriptor[44:])) << 16

			bitmapChecksum |= uint32(order.Uint16(descriptor[56:])) << 16
		}

		if diskLayout.checksums {
			var number [4]byte

			order.PutUint32(number[:], uint32(index))

			checksum := order.Uint16(descriptor[30:])
			clear(descriptor[30:32])

			seed := crc.CRC32c(diskLayout.seed, number[:])

			if uint16(crc.CRC32c(seed, descriptor)) != checksum {
				return fmt.Errorf("invalid descriptor checksum in block group %d", index)
			}
		}

		groupBlocks := min(uint64(blocksPerGroup), diskLayout.blocks-uint64(index)*blocksPerGroup)
		if group.bitmap >= diskLayout.blocks || group.inodeBitmap >= diskLayout.blocks || group.inodeTable >= diskLayout.blocks || uint64(group.free) > groupBlocks {
			return fmt.Errorf("invalid metadata locations or free count in block group %d", index)
		}

		totalFree += uint64(group.free)

		// Uninitialized bitmaps are implicit, not on-disk allocation maps. Never punch their groups.
		if group.uninitialized {
			if !diskLayout.checksums {
				return errors.New("uninitialized block groups require metadata checksums")
			}

			continue
		}

		bitmap := diskLayout.bitmaps[index*blockSize:][:blockSize]

		_, err = disk.ReadAt(bitmap, int64(group.bitmap)*blockSize)
		if err != nil {
			return err
		}

		if diskLayout.checksums {
			checksum := crc.CRC32c(diskLayout.seed, bitmap)

			if diskLayout.descriptorSize == 32 {
				checksum &= 0xffff
			}

			if checksum != bitmapChecksum {
				return fmt.Errorf("invalid bitmap checksum in block group %d", index)
			}
		}

		var free uint32

		for block := range groupBlocks {
			if bitmap[block/8]&(1<<(block%8)) == 0 {
				free++
			}
		}

		if free != group.free {
			return fmt.Errorf("inconsistent free block count in group %d; run contain repair first", index)
		}
	}

	if totalFree != diskLayout.freeBlocks {
		return errors.New("inconsistent filesystem free block count; run contain repair first")
	}

	return diskLayout.validateMetadata()
}

func (diskLayout *layout) validateMetadata() error {
	header := diskLayout.superblock[:]
	order := binary.LittleEndian

	inodesPerGroup := uint64(order.Uint32(header[40:]))
	inodeSize := uint64(order.Uint16(header[88:]))

	if inodesPerGroup == 0 || inodesPerGroup > blockSize*8 || inodeSize < 128 || inodeSize > blockSize || blockSize%inodeSize != 0 {
		return errors.New("invalid inode table dimensions")
	}

	inodeBlocks := (inodesPerGroup*inodeSize + blockSize - 1) / blockSize
	descriptorBlocks := (uint64(len(diskLayout.groups)*diskLayout.descriptorSize) + blockSize - 1) / blockSize
	reserved := uint64(order.Uint16(header[206:]))
	compatible := order.Uint32(header[92:])
	readOnly := order.Uint32(header[100:])

	for index := range diskLayout.groups {
		group := &diskLayout.groups[index]

		err := diskLayout.requireAllocated(group.bitmap, 1)
		if err != nil {
			return err
		}

		err = diskLayout.requireAllocated(group.inodeBitmap, 1)
		if err != nil {
			return err
		}

		err = diskLayout.requireAllocated(group.inodeTable, inodeBlocks)
		if err != nil {
			return err
		}

		backup := index == 0

		switch {
		case compatible&0x200 != 0:
			backup = backup || uint32(index) == order.Uint32(header[588:]) || uint32(index) == order.Uint32(header[592:])
		case readOnly&1 != 0:
			backup = backup || index == 1 || powerOf(index, 3) || powerOf(index, 5) || powerOf(index, 7)
		default:
			backup = true
		}

		if backup {
			start := uint64(index) * blocksPerGroup

			err = diskLayout.requireAllocated(start, 1+descriptorBlocks+reserved)
			if err != nil {
				return err
			}

			if index != 0 {
				diskLayout.backups = append(diskLayout.backups, start)
			}
		}
	}

	return nil
}

func (diskLayout *layout) requireAllocated(start, count uint64) error {
	if start >= diskLayout.blocks || count > diskLayout.blocks-start {
		return errors.New("filesystem metadata extends beyond the disk")
	}

	for block := start; block < start+count; block++ {
		group := block / blocksPerGroup
		if diskLayout.groups[group].uninitialized {
			continue
		}

		index := group*blockSize + block%blocksPerGroup/8
		if diskLayout.bitmaps[index]&(1<<(block%8)) == 0 {
			return fmt.Errorf("metadata block %d is marked free; run contain repair first", block)
		}
	}

	return nil
}

func (diskLayout *layout) setState(disk *os.File, state uint16) error {
	var header [superblockSize]byte

	// Restore backups first: the primary must remain dirty until all metadata writes finish.
	for _, block := range diskLayout.backups {
		err := writeState(disk, int64(block)*blockSize, state, diskLayout.checksums, header[:])
		if err != nil {
			return err
		}
	}

	err := writeState(disk, superblockOffset, state, diskLayout.checksums, header[:])
	if err != nil {
		return err
	}

	return disk.Sync()
}

func readLayout(disk *os.File, clean bool) (*layout, error) {
	info, err := disk.Stat()
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Size() < blockSize {
		return nil, errors.New("disk must be a nonempty regular file")
	}

	diskLayout := &layout{}

	_, err = disk.ReadAt(diskLayout.superblock[:], superblockOffset)
	if err != nil {
		return nil, err
	}

	err = diskLayout.validateHeader(info.Size(), clean)
	if err != nil {
		return nil, err
	}

	err = diskLayout.readGroups(disk)
	if err != nil {
		return nil, err
	}

	return diskLayout, nil
}

func writeState(disk *os.File, offset int64, state uint16, checksums bool, header []byte) error {
	_, err := disk.ReadAt(header, offset)
	if err != nil {
		return err
	}

	if binary.LittleEndian.Uint16(header[56:]) != 0xef53 {
		return errors.New("invalid superblock signature")
	}

	binary.LittleEndian.PutUint16(header[58:], state)

	if checksums {
		checksum := crc.CRC32c(^uint32(0), header[:1020])
		binary.LittleEndian.PutUint32(header[1020:], checksum)
	}

	_, err = disk.WriteAt(header, offset)

	return err
}

func powerOf(value, base int) bool {
	if value < base {
		return false
	}

	for value%base == 0 {
		value /= base
	}

	return value == 1
}
