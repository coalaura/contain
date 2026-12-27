package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/imageclean"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/pathutil"
)

func validateStartupClean(directories []string, mounts []mount.Mount) error {
	err := imageclean.ValidateDirectories(directories)
	if err != nil {
		return err
	}

	for _, directory := range directories {
		for index := range mounts {
			guest := mounts[index].GuestPath
			if pathutil.GuestWithin(directory, guest) || pathutil.GuestWithin(guest, directory) {
				return fmt.Errorf("machine.clean: %q overlaps host mount %s", directory, guest)
			}
		}
	}

	return nil
}

func inspectTemporaryCaches(ctx context.Context) bool {
	disk, err := os.Open(config.Machine.Disk)
	if err != nil {
		return false
	}

	defer disk.Close()

	return imageclean.InspectCaches(ctx, disk, config.Machine.Cache) == nil
}

func cleanStartup(ctx context.Context, temporary bool) (bool, error) {
	if temporary || len(config.Machine.Clean) == 0 && !config.Machine.Cache.Enabled {
		return false, nil
	}

	disk, err := os.OpenFile(config.Machine.Disk, os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("open image for startup cleanup: %w", err)
	}

	defer disk.Close()

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	if len(config.Machine.Clean) > 0 {
		logStartupStep(timer, "Cleaning startup directories offline...")

		result, cleanErr := imageclean.Directories(ctx, disk, config.Machine.Clean)
		if cleanErr != nil {
			return false, fmt.Errorf("startup cleanup (%d entries removed): %w", result.Removed, cleanErr)
		}

		log.Subf("Removed %d entries; freed %s inside the guest.\n", result.Removed, image.FormatSize(result.FreedBytes))
	}

	skipCacheStartup := false

	if config.Machine.Cache.Enabled {
		logStartupStep(timer, "Maintaining guest caches offline...")

		results, cacheErr := imageclean.Caches(ctx, disk, config.Machine.Cache)
		if errors.Is(cacheErr, imageclean.ErrCacheFallback) {
			log.Subf("Using guest startup cache maintenance: %v\n", cacheErr)
		} else if cacheErr != nil {
			return false, cacheErr
		} else {
			skipCacheStartup = true
		}

		for _, result := range results {
			log.Subf("%s cache: removed=%d before=%d after=%d target=%d retained=%q\n", result.Type, result.Removed, result.Before, result.After, result.Target, result.Deferred)
		}
	}

	return skipCacheStartup, disk.Close()
}
