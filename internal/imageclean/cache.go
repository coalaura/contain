package imageclean

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/coalaura/contain/internal/cache"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/ext4"
)

type cacheCleaner struct {
	cleaner
	ctx     context.Context
	disk    *os.File
	layout  *layout
	scanner *cacheScanner
	dirty   bool
}

type cacheRoot struct {
	cleanup   *cacheCleaner
	directory string
}

// ErrCacheFallback means the disk was not changed and startup maintenance can run in the guest.
var ErrCacheFallback = errors.New("offline cache maintenance unavailable")

func (cleanup *cacheCleaner) begin() error {
	if cleanup.dirty {
		return nil
	}

	// Reopen after persisting the dirty state so the writer cannot overwrite it
	// with the clean superblock it read during the scan.
	cleanup.dirty = true
	cleanup.scanner = nil

	err := cleanup.layout.setState(cleanup.disk, 0)
	if err != nil {
		return err
	}

	err = cleanup.filesystem.Close()
	if err != nil {
		return err
	}

	cleanup.filesystem, err = ext4.Read(file.New(cleanup.disk, false), int64(cleanup.layout.blocks)*blockSize, 0, 512)
	return err
}

func (root cacheRoot) ReadDir(name string, entry os.DirEntry) ([]os.DirEntry, error) {
	err := root.cleanup.ctx.Err()
	if err != nil {
		return nil, err
	}

	directory := path.Join(root.directory, name)

	// The root and directories returned by this reader were already checked.
	// Only fixed bucket paths still need their components checked for symlinks.
	if name != "." && entry == nil {
		found, inspectErr := root.cleanup.inspectDirectory(directory, true)
		if inspectErr != nil {
			return nil, inspectErr
		}

		if !found {
			return nil, os.ErrNotExist
		}
	} else if entry != nil && (!entry.IsDir() || entry.Type()&fs.ModeSymlink != 0) {
		return nil, fmt.Errorf("cache entry %s is not a directory", directory)
	}

	entries, err := root.cleanup.filesystem.ReadDir(directory)
	if err != nil {
		return nil, err
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return nil, fmt.Errorf("invalid cache entry in %s", directory)
		}
	}

	return entries, nil
}

func (root cacheRoot) Measure(name string, entry os.DirEntry) (cache.State, error) {
	filename := path.Join(root.directory, name)

	var (
		info fs.FileInfo
		err  error
	)

	if entry != nil {
		// disk-fs already loaded the inode while reading its parent directory.
		info, err = entry.Info()
	} else {
		info, err = root.cleanup.filesystem.Stat(filename)
	}

	if err != nil {
		return cache.State{}, err
	}

	return root.cleanup.measure(filename, info)
}

func (root cacheRoot) Remove(name string) error {
	err := root.cleanup.ctx.Err()
	if err != nil {
		return err
	}

	err = root.cleanup.begin()
	if err != nil {
		return err
	}

	filename := path.Join(root.directory, name)

	info, err := root.cleanup.filesystem.Stat(filename)
	if err != nil {
		return err
	}

	if info.IsDir() {
		err = root.cleanup.clearDirectory(root.cleanup.ctx, filename)
		if err != nil {
			return err
		}
	}

	return root.cleanup.filesystem.Remove(filename)
}

func (cleanup *cacheCleaner) measure(filename string, info fs.FileInfo) (cache.State, error) {
	err := cleanup.ctx.Err()
	if err != nil {
		return cache.State{}, err
	}

	mode := info.Mode()
	if !mode.IsRegular() && !mode.IsDir() && mode&fs.ModeSymlink == 0 {
		return cache.State{}, fmt.Errorf("cache entry %s is not a regular file or directory", filename)
	}

	stat, ok := info.Sys().(*ext4.StatT)
	if !ok {
		return cache.State{}, fmt.Errorf("cache entry %s has no ext4 metadata", filename)
	}

	state := cache.State{
		Bytes:    stat.Blocks * 512,
		Used:     max(stat.AccessTime.UnixNano(), info.ModTime().UnixNano(), stat.ChangeTime.UnixNano()),
		Modified: info.ModTime().UnixNano(),
		Inode:    uint64(stat.Ino),
	}

	if !info.IsDir() {
		return state, nil
	}

	if !cleanup.dirty && cleanup.layout != nil {
		if cleanup.scanner == nil {
			cleanup.scanner = &cacheScanner{disk: cleanup.disk, layout: cleanup.layout, ctx: cleanup.ctx}
		}

		measured, scanErr := cleanup.scanner.measure(stat.Ino, 0)
		if !errors.Is(scanErr, errCacheScanUnsupported) {
			return measured, scanErr
		}
	}

	entries, err := cleanup.filesystem.ReadDir(filename)
	if err != nil {
		return cache.State{}, err
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return cache.State{}, fmt.Errorf("invalid cache entry in %s", filename)
		}

		childInfo, infoErr := entry.Info()
		if infoErr != nil {
			return cache.State{}, infoErr
		}

		child, childErr := cleanup.measure(path.Join(filename, name), childInfo)
		if childErr != nil {
			return cache.State{}, childErr
		}

		state.Bytes += child.Bytes
		state.Used = max(state.Used, child.Used)
	}

	return state, nil
}

func (cleanup *cacheCleaner) maintain(config cache.Config, capacity uint64) ([]cache.Result, error) {
	stores := config.Stores()
	results := make([]cache.Result, 0, len(stores))

	for _, store := range stores {
		if !store.Policy.Enabled {
			continue
		}

		root := cacheRoot{cleanup: cleanup, directory: strings.TrimPrefix(store.Path, "/")}

		found, err := cleanup.inspectDirectory(root.directory, true)
		if err != nil {
			return results, err
		}

		if !found {
			continue
		}

		result, err := cache.CleanRoot(root, store, capacity, cache.Offline)
		if err != nil {
			return results, fmt.Errorf("%s cache: %w", store.Name, err)
		}

		results = append(results, result)
	}

	return results, cleanup.ctx.Err()
}

// Caches applies startup cache policies while the caller exclusively owns the offline image.
// A scan below the limits never opens a writer or changes the filesystem's clean state.
func Caches(ctx context.Context, disk *os.File, config cache.Config) ([]cache.Result, error) {
	diskLayout, err := readLayout(disk, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCacheFallback, err)
	}

	// Match ext4 statfs rather than charging filesystem metadata against percentage budgets.
	// With no recorded overhead the kernel computes it at mount time; let it do that work.
	overhead := uint64(binary.LittleEndian.Uint32(diskLayout.superblock[0x248:]))
	if overhead == 0 || overhead >= diskLayout.blocks {
		return nil, fmt.Errorf("%w: filesystem overhead is not recorded", ErrCacheFallback)
	}

	storage := &cacheReadStorage{Storage: file.New(disk, true)}

	filesystem, err := ext4.Read(storage, int64(diskLayout.blocks)*blockSize, 0, 512)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCacheFallback, err)
	}

	cleanup := &cacheCleaner{
		filesystem: filesystem,
		ctx:        ctx,
		disk:       disk,
		layout:     diskLayout,
	}

	results, err := cleanup.maintain(config, (diskLayout.blocks-overhead)*blockSize)

	if cleanup.filesystem != nil {
		err = errors.Join(err, cleanup.filesystem.Close())
	}

	if !cleanup.dirty {
		if err != nil && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", ErrCacheFallback, err)
		}

		return results, err
	}

	err = errors.Join(err, disk.Sync())
	if err != nil {
		return results, fmt.Errorf("cache cleanup stopped: %w; run contain repair before using the image", err)
	}

	after, err := readLayout(disk, false)
	if err != nil {
		return results, fmt.Errorf("validate cache cleanup: %w; run contain repair before using the image", err)
	}

	err = after.setState(disk, 1)
	return results, err
}
