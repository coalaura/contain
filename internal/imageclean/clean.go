package imageclean

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/ext4"
)

type Result struct {
	Removed    int
	FreedBytes int64
}

type cleaner struct {
	filesystem *ext4.FileSystem
	result     Result
}

var systemCaches = [...]string{"tmp", "var/tmp", "var/cache/apk"}

var homeCaches = [...]string{
	".cache/go-build",
	".cache/pip",
	".cache/uv",
	".cache/yarn",
	".cache/opencode",
	".npm/_cacache",
	".npm/_logs",
	".npm/_npx",
	".bun/install/cache",
	"go/pkg/mod",
}

func (cleanup *cleaner) clearDirectory(ctx context.Context, directory string) error {
	entries, err := cleanup.filesystem.ReadDir(directory)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		err = ctx.Err()
		if err != nil {
			return err
		}

		name := entry.Name()
		if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return fmt.Errorf("invalid entry in %s", directory)
		}

		filename := path.Join(directory, name)

		if entry.IsDir() {
			err = cleanup.clearDirectory(ctx, filename)
			if err != nil {
				return err
			}
		}

		err = cleanup.filesystem.Remove(filename)
		if err != nil {
			return fmt.Errorf("remove /%s: %w", filename, err)
		}

		cleanup.result.Removed++
	}

	return nil
}

func (cleanup *cleaner) clearCache(ctx context.Context, directory string) error {
	found, err := cleanup.directoryExists(directory)
	if err != nil || !found {
		return err
	}

	return cleanup.clearDirectory(ctx, directory)
}

func (cleanup *cleaner) clearHome(ctx context.Context, directory string) error {
	for _, cache := range homeCaches {
		err := cleanup.clearCache(ctx, path.Join(directory, cache))
		if err != nil {
			return err
		}
	}

	return nil
}

func (cleanup *cleaner) directoryExists(directory string) (bool, error) {
	return cleanup.inspectDirectory(directory, false)
}

func (cleanup *cleaner) inspectDirectory(directory string, strict bool) (bool, error) {
	parent := "."

	// Inspect each component without following symlinks, including symlinked home/cache roots.
	for component := range strings.SplitSeq(directory, "/") {
		entries, err := cleanup.filesystem.ReadDir(parent)
		if err != nil {
			return false, err
		}

		found := false

		for _, entry := range entries {
			if entry.Name() != component {
				continue
			}

			if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
				if strict {
					return false, fmt.Errorf("/%s: %s is not a directory or is a symlink", directory, path.Join(parent, component))
				}

				return false, nil
			}

			found = true

			break
		}

		if !found {
			return false, nil
		}

		parent = path.Join(parent, component)
	}

	return true, nil
}

func (cleanup *cleaner) clean(ctx context.Context) error {
	for _, directory := range systemCaches {
		err := cleanup.clearCache(ctx, directory)
		if err != nil {
			return err
		}
	}

	err := cleanup.clearHome(ctx, "root")
	if err != nil {
		return err
	}

	found, err := cleanup.directoryExists("home")
	if err != nil || !found {
		return err
	}

	entries, err := cleanup.filesystem.ReadDir("home")
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}

		err = cleanup.clearHome(ctx, path.Join("home", entry.Name()))
		if err != nil {
			return err
		}
	}

	return nil
}

// Run removes known caches from an exclusively locked, offline disk, then punches free blocks.
func Run(ctx context.Context, disk *os.File) (Result, error) {
	return run(ctx, disk, nil, true)
}

func run(ctx context.Context, disk *os.File, directories []string, reclaim bool) (Result, error) {
	diskLayout, err := readLayout(disk, true)
	if err != nil {
		return Result{}, err
	}

	err = ctx.Err()
	if err != nil {
		return Result{}, err
	}

	if directories != nil {
		needed, err := inspectDirectories(ctx, disk, diskLayout, directories)
		if err != nil || !needed {
			return Result{}, err
		}
	}

	if reclaim {
		err = prepareReclaim(disk)
		if err != nil {
			return Result{}, err
		}
	}

	err = ctx.Err()
	if err != nil {
		return Result{}, err
	}

	// The native writer does not journal. Persist the dirty state before reading it into the
	// writer, so every subsequent superblock write preserves it until cleanup finishes.
	err = diskLayout.setState(disk, 0)
	if err != nil {
		return Result{}, err
	}

	filesystem, err := ext4.Read(file.New(disk, false), int64(diskLayout.blocks)*blockSize, 0, 512)
	if err != nil {
		return Result{}, fmt.Errorf("open ext4 filesystem: %w; run contain repair before using the image", err)
	}

	cleanup := &cleaner{filesystem: filesystem}

	if directories == nil {
		err = cleanup.clean(ctx)
	} else {
		err = cleanup.clearDirectories(ctx, directories)
	}

	closeErr := filesystem.Close()

	err = errors.Join(err, closeErr, disk.Sync())
	if err != nil {
		return cleanup.result, fmt.Errorf("cleanup stopped: %w; run contain repair before using the image", err)
	}

	after, err := readLayout(disk, false)
	if err != nil {
		return cleanup.result, fmt.Errorf("validate cleaned filesystem: %w; run contain repair before using the image", err)
	}

	err = after.setState(disk, 1)
	if err != nil {
		return cleanup.result, err
	}

	cleanup.result.FreedBytes = (int64(after.freeBlocks) - int64(diskLayout.freeBlocks)) * blockSize

	if reclaim {
		err = after.reclaim(ctx, disk)
	}

	return cleanup.result, errors.Join(err, disk.Sync())
}
