package imageclean

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/coalaura/contain/internal/cache"
	"github.com/diskfs/go-diskfs/filesystem/ext4/crc"
)

const (
	cacheScanMaxDepth = 1024
	cacheScanPages    = 256
)

// The scanner only reads an exclusively owned, clean image. Its inode pages are
// discarded before the first write; mutations continue to use diskfs.
type cacheScanner struct {
	disk   io.ReaderAt
	layout *layout
	ctx    context.Context
	pages  [cacheScanPages]cacheInodePage
	frames []*cacheScanFrame
}

type cacheInodePage struct {
	block uint64
	data  [blockSize]byte
}

type cacheScanFrame struct {
	inode uint32
	data  [blockSize]byte
}

var errCacheScanUnsupported = errors.New("unsupported cache scan layout")

func (scanner *cacheScanner) measure(number uint32, depth int) (cache.State, error) {
	err := scanner.ctx.Err()
	if err != nil {
		return cache.State{}, err
	}

	inode, err := scanner.readInode(number)
	if err != nil {
		return cache.State{}, err
	}

	mode := binary.LittleEndian.Uint16(inode) & 0xf000
	if mode != 0x4000 && mode != 0x8000 && mode != 0xa000 {
		return cache.State{}, fmt.Errorf("cache inode %d is not a regular file, directory or symlink", number)
	}

	blocks := uint64(binary.LittleEndian.Uint32(inode[0x1c:]))

	if binary.LittleEndian.Uint32(scanner.layout.superblock[0x64:])&0x8 != 0 {
		blocks |= uint64(binary.LittleEndian.Uint16(inode[0x74:])) << 32
	}

	modified := cacheInodeTime(inode, 0x10, 0x88)
	state := cache.State{
		Bytes:    blocks * 512,
		Used:     max(modified, cacheInodeTime(inode, 0x8, 0x8c), cacheInodeTime(inode, 0xc, 0x84)),
		Modified: modified,
		Inode:    uint64(number),
	}

	if mode != 0x4000 {
		return state, nil
	}

	flags := binary.LittleEndian.Uint32(inode[0x20:])
	// Uncommon directory formats retain diskfs's general-purpose reader.
	if flags&0x80000 == 0 || flags&(0x1000|0x10000000) != 0 {
		return cache.State{}, errCacheScanUnsupported
	}

	if depth >= cacheScanMaxDepth {
		return cache.State{}, errors.New("cache directory nesting is too deep")
	}

	for _, ancestor := range scanner.frames[:min(depth, len(scanner.frames))] {
		if ancestor.inode == number {
			return cache.State{}, fmt.Errorf("cycle at cache inode %d", number)
		}
	}

	if depth == len(scanner.frames) {
		// One buffer per active directory keeps parent entries intact during recursion.
		scanner.frames = append(scanner.frames, new(cacheScanFrame))
	}

	frame := scanner.frames[depth]
	frame.inode = number

	size := uint64(binary.LittleEndian.Uint32(inode[4:])) | uint64(binary.LittleEndian.Uint32(inode[0x6c:]))<<32
	seed := cacheInodeSeed(scanner.layout.seed, number, binary.LittleEndian.Uint32(inode[0x64:]))

	// Copy the inline extent root before recursion can replace its cached inode page.
	var extents [60]byte

	copy(extents[:], inode[0x28:0x64])

	if binary.LittleEndian.Uint16(extents[:]) != 0xf30a {
		return cache.State{}, fmt.Errorf("invalid extent header in cache inode %d", number)
	}

	if binary.LittleEndian.Uint16(extents[6:]) != 0 {
		return cache.State{}, errCacheScanUnsupported
	}

	count := int(binary.LittleEndian.Uint16(extents[2:]))
	maximum := int(binary.LittleEndian.Uint16(extents[4:]))

	if count == 0 || count > maximum || maximum > 4 || size == 0 || size%blockSize != 0 {
		return cache.State{}, fmt.Errorf("invalid directory extents in cache inode %d", number)
	}

	var logical uint64

	for index := range count {
		extent := extents[12+index*12:]
		start := uint64(binary.LittleEndian.Uint32(extent[8:])) | uint64(binary.LittleEndian.Uint16(extent[6:]))<<32

		length := uint64(binary.LittleEndian.Uint16(extent[4:]))
		if length == 0 || length > 32768 || uint64(binary.LittleEndian.Uint32(extent)) != logical || logical+length > size/blockSize {
			return cache.State{}, fmt.Errorf("invalid directory extent in cache inode %d", number)
		}

		err = scanner.layout.requireAllocated(start, length)
		if err != nil {
			return cache.State{}, err
		}

		for block := range length {
			err = scanner.ctx.Err()
			if err != nil {
				return cache.State{}, err
			}

			_, err = scanner.disk.ReadAt(frame.data[:], int64(start+block)*blockSize)
			if err != nil {
				return cache.State{}, err
			}

			err = scanner.measureEntries(frame.data[:], seed, depth, &state)
			if err != nil {
				return cache.State{}, err
			}
		}

		logical += length
	}

	if logical != size/blockSize {
		return cache.State{}, fmt.Errorf("incomplete directory extents in cache inode %d", number)
	}

	return state, nil
}

func (scanner *cacheScanner) measureEntries(data []byte, seed uint32, depth int, state *cache.State) error {
	if scanner.layout.checksums {
		tail := data[len(data)-12:]
		if binary.LittleEndian.Uint32(tail) != 0 || binary.LittleEndian.Uint16(tail[4:]) != 12 || tail[6] != 0 || tail[7] != 0xde {
			return fmt.Errorf("invalid directory checksum tail in cache inode %d", state.Inode)
		}

		data = data[:len(data)-12]
		if crc.CRC32c(seed, data) != binary.LittleEndian.Uint32(tail[8:]) {
			return fmt.Errorf("directory checksum mismatch in cache inode %d", state.Inode)
		}
	}

	for len(data) != 0 {
		if len(data) < 8 {
			return fmt.Errorf("truncated directory entry in cache inode %d", state.Inode)
		}

		number := binary.LittleEndian.Uint32(data)

		length := int(binary.LittleEndian.Uint16(data[4:]))
		nameLength := int(data[6])

		if length < 8 || length%4 != 0 || length > len(data) || nameLength > length-8 {
			return fmt.Errorf("invalid directory entry in cache inode %d", state.Inode)
		}

		name := data[8 : 8+nameLength]
		data = data[length:]

		if number == 0 || bytes.Equal(name, []byte(".")) || bytes.Equal(name, []byte("..")) {
			continue
		}

		if len(name) == 0 || bytes.IndexByte(name, '/') >= 0 || bytes.IndexByte(name, 0) >= 0 {
			return fmt.Errorf("invalid directory name in cache inode %d", state.Inode)
		}

		child, err := scanner.measure(number, depth+1)
		if err != nil {
			return err
		}

		state.Bytes += child.Bytes
		state.Used = max(state.Used, child.Used)
	}

	return nil
}

func (scanner *cacheScanner) readInode(number uint32) ([]byte, error) {
	header := scanner.layout.superblock[:]
	inodeSize := uint64(binary.LittleEndian.Uint16(header[0x58:]))
	perGroup := binary.LittleEndian.Uint32(header[0x28:])

	if inodeSize < 256 {
		return nil, errCacheScanUnsupported
	}

	if number == 0 || number > binary.LittleEndian.Uint32(header) {
		return nil, fmt.Errorf("invalid cache inode %d", number)
	}

	group := uint64(number-1) / uint64(perGroup)
	if group >= uint64(len(scanner.layout.groups)) {
		return nil, fmt.Errorf("invalid block group for cache inode %d", number)
	}

	offset := uint64((number-1)%perGroup) * inodeSize

	block := scanner.layout.groups[group].inodeTable + offset/blockSize
	page := &scanner.pages[block%uint64(len(scanner.pages))]

	if page.block != block {
		page.block = 0

		_, err := scanner.disk.ReadAt(page.data[:], int64(block)*blockSize)
		if err != nil {
			return nil, err
		}

		page.block = block
	}

	inode := page.data[offset%blockSize : offset%blockSize+inodeSize]

	if scanner.layout.checksums {
		checksum := uint32(binary.LittleEndian.Uint16(inode[0x7c:])) | uint32(binary.LittleEndian.Uint16(inode[0x82:]))<<16
		seed := cacheInodeSeed(scanner.layout.seed, number, binary.LittleEndian.Uint32(inode[0x64:]))

		var zero [2]byte

		actual := crc.CRC32c(seed, inode[:0x7c])
		actual = crc.CRC32c(actual, zero[:])
		actual = crc.CRC32c(actual, inode[0x7e:0x82])
		actual = crc.CRC32c(actual, zero[:])
		actual = crc.CRC32c(actual, inode[0x84:])

		if checksum != actual {
			return nil, fmt.Errorf("checksum mismatch in cache inode %d", number)
		}
	}

	return inode, nil
}

func cacheInodeTime(inode []byte, secondsOffset, extraOffset int) int64 {
	seconds := int64(int32(binary.LittleEndian.Uint32(inode[secondsOffset:])))
	extra := binary.LittleEndian.Uint32(inode[extraOffset:])
	seconds += int64(extra&3) << 32

	return seconds*1e9 + int64(extra>>2)
}

func cacheInodeSeed(seed, number, generation uint32) uint32 {
	var data [8]byte

	binary.LittleEndian.PutUint32(data[:], number)
	binary.LittleEndian.PutUint32(data[4:], generation)

	return crc.CRC32c(seed, data[:])
}
