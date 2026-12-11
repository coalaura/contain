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

func cleanStartup(ctx context.Context, temporary bool) error {
	if temporary || len(config.Machine.Clean) == 0 {
		return nil
	}

	disk, err := os.OpenFile(config.Machine.Disk, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open image for startup cleanup: %w", err)
	}

	defer disk.Close()

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	logStartupStep(timer, "Cleaning startup directories offline...")

	result, err := imageclean.Directories(ctx, disk, config.Machine.Clean)
	closeErr := disk.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			log.Subln(err.Error())
		}

		return fmt.Errorf("startup cleanup (%d entries removed): %w", result.Removed, err)
	}

	log.Subf("Removed %d entries; freed %s inside the guest.\n", result.Removed, image.FormatSize(result.FreedBytes))

	return nil
}
