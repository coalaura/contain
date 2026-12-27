package imageclean

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/image"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/ext4"
)

type cacheCleaner struct {
	cleaner
	ctx      context.Context
	disk     *os.File
	layout   *layout
	scanner  *cacheScanner
	removals []cacheRemoval
	dirty    bool
}

type cacheRemoval struct {
	filename string
	isDir    bool
}

type cacheRoot struct {
	cleanup   *cacheCleaner
	directory string
}

// ErrCacheFallback means the disk was not changed and startup maintenance can run in the guest.
var ErrCacheFallback = errors.New("offline cache maintenance unavailable")

func (cleanup *cacheCleaner) begin() error {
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

// The exclusive image lock keeps candidates stable until every store has
// passed inspection. Preserve policy order, including Zig manifests first.
func (root cacheRoot) Remove(name string) error {
	err := root.cleanup.ctx.Err()
	if err != nil {
		return err
	}

	filename := path.Join(root.directory, name)

	info, err := root.cleanup.filesystem.Stat(filename)
	if err != nil {
		return err
	}

	root.cleanup.removals = append(root.cleanup.removals, cacheRemoval{filename: filename, isDir: info.IsDir()})

	return nil
}

func (cleanup *cacheCleaner) apply() error {
	err := cleanup.ctx.Err()
	if err != nil || len(cleanup.removals) == 0 {
		return err
	}

	err = cleanup.begin()
	if err != nil {
		return err
	}

	for _, entry := range cleanup.removals {
		err = cleanup.ctx.Err()
		if err != nil {
			return err
		}

		if entry.isDir {
			err = cleanup.clearDirectory(cleanup.ctx, entry.filename)
			if err != nil {
				return err
			}
		}

		err = cleanup.filesystem.Remove(entry.filename)
		if err != nil {
			return fmt.Errorf("remove /%s: %w", entry.filename, err)
		}
	}

	return cleanup.ctx.Err()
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

func (cleanup *cacheCleaner) maintain(config cache.Config, capacity uint64, mode cache.Mode) ([]cache.Result, error) {
	stores := config.Stores()
	results := make([]cache.Result, 0, len(stores))

	for _, store := range stores {
		if !store.Policy.Enabled {
			continue
		}

		root := cacheRoot{cleanup: cleanup, directory: strings.TrimPrefix(store.Path, "/")}

		found, err := cleanup.inspectDirectory(root.directory, true)
		if err != nil {
			return nil, err
		}

		if !found {
			continue
		}

		result, err := cache.CleanRoot(root, store, capacity, mode)
		if err != nil {
			return nil, fmt.Errorf("%s cache: %w", store.Name, err)
		}

		results = append(results, result)
	}

	if mode == cache.Inspect {
		return results, cleanup.ctx.Err()
	}

	err := cleanup.apply()
	if err != nil {
		return nil, err
	}

	return results, nil
}

// Caches applies startup cache policies while the caller exclusively owns the offline image.
// A scan below the limits never opens a writer or changes the filesystem's clean state.
func Caches(ctx context.Context, disk *os.File, config cache.Config) ([]cache.Result, error) {
	return scanCaches(ctx, disk, config, cache.Offline)
}

// InspectCaches never changes the base image. Any error, including an overage,
// requires the guest to apply its normal startup policy in the writable overlay.
func InspectCaches(ctx context.Context, disk *os.File, config cache.Config) error {
	_, err := scanCaches(ctx, disk, config, cache.Inspect)
	return err
}

func scanCaches(ctx context.Context, disk *os.File, config cache.Config, mode cache.Mode) ([]cache.Result, error) {
	diskLayout, err := readLayout(disk, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCacheFallback, err)
	}

	dataBlocks, err := image.Ext4DataBlocks(&diskLayout.superblock, diskLayout.blocks, diskLayout.freeBlocks)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCacheFallback, err)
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

	results, err := cleanup.maintain(config, dataBlocks*blockSize, mode)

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
