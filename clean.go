package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/imageclean"
	"github.com/urfave/cli/v3"
)

func clean(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	name := command.String("image")

	err := image.ValidateName(name)
	if err != nil {
		return err
	}

	images, err := image.Directory()
	if err != nil {
		return err
	}

	directory := filepath.Join(images, name)

	lock, err := image.Lock(directory)
	if err != nil {
		return err
	}

	defer lock.Close()

	before, err := image.Size(ctx, directory)
	if err != nil {
		return err
	}

	disk, err := os.OpenFile(filepath.Join(directory, "disk.raw"), os.O_RDWR, 0)
	if err != nil {
		return err
	}

	defer disk.Close()

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Stepf("Cleaning image %q offline...", name)

	result, err := imageclean.Run(ctx, disk)
	closeErr := disk.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			log.Subln(err.Error())
		}

		return fmt.Errorf("clean image %q (%d entries removed): %w", name, result.Removed, err)
	}

	after, err := image.Size(ctx, directory)
	if err != nil {
		return err
	}

	log.Successf("Removed %d cache and temporary entries; freed %s inside the guest.\n", result.Removed, image.FormatSize(result.FreedBytes))
	log.Subf("Reclaimed %s of host allocation (%s -> %s).\n", image.FormatSize(max(0, before.Allocated-after.Allocated)), image.FormatSize(before.Allocated), image.FormatSize(after.Allocated))

	return nil
}
