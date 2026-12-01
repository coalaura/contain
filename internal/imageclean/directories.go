package imageclean

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/coalaura/contain/internal/pathutil"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/ext4"
)

var systemMounts = [...]string{"/proc", "/sys", "/dev", "/run"}

func (cleanup *cleaner) clearDirectories(ctx context.Context, directories []string) error {
	for _, directory := range directories {
		err := cleanup.clearCache(ctx, strings.TrimPrefix(directory, "/"))
		if err != nil {
			return err
		}
	}

	return nil
}

func (cleanup *cleaner) inspectDirectories(ctx context.Context, directories []string) (bool, error) {
	needed := false

	// Validate every target before changing the disk, even if an earlier target has contents.
	for _, directory := range directories {
		err := ctx.Err()
		if err != nil {
			return false, err
		}

		relative := strings.TrimPrefix(directory, "/")

		found, err := cleanup.inspectDirectory(relative, true)
		if err != nil {
			return false, err
		}

		if !found {
			continue
		}

		entries, err := cleanup.filesystem.ReadDir(relative)
		if err != nil {
			return false, err
		}

		needed = needed || len(entries) > 0
	}

	return needed, nil
}

// Directories clears configured directory contents on an exclusively locked, offline disk.
// It preserves the target directories and does not reclaim host allocation.
func Directories(ctx context.Context, disk *os.File, directories []string) (Result, error) {
	err := ValidateDirectories(directories)
	if err != nil || len(directories) == 0 {
		return Result{}, err
	}

	return run(ctx, disk, directories, false)
}

func ValidateDirectories(directories []string) error {
	for index, directory := range directories {
		_, err := pathutil.Guest(directory)
		if err != nil || !path.IsAbs(directory) {
			return fmt.Errorf("machine.clean[%d]: must be a canonical absolute guest directory other than /", index)
		}

		for _, system := range systemMounts {
			if pathutil.GuestWithin(directory, system) || pathutil.GuestWithin(system, directory) {
				return fmt.Errorf("machine.clean[%d]: %q overlaps system mount %s", index, directory, system)
			}
		}

		for _, previous := range directories[:index] {
			if pathutil.GuestWithin(directory, previous) || pathutil.GuestWithin(previous, directory) {
				return fmt.Errorf("machine.clean[%d]: %q overlaps cleanup directory %s", index, directory, previous)
			}
		}
	}

	return nil
}

func inspectDirectories(ctx context.Context, disk *os.File, diskLayout *layout, directories []string) (bool, error) {
	filesystem, err := ext4.Read(file.New(disk, true), int64(diskLayout.blocks)*blockSize, 0, 512)
	if err != nil {
		return false, err
	}

	cleanup := &cleaner{filesystem: filesystem}
	needed, err := cleanup.inspectDirectories(ctx, directories)

	return needed, errors.Join(err, filesystem.Close())
}
