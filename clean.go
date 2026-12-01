package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/coalaura/contain/internal/imageclean"
	"github.com/urfave/cli/v3"
)

func clean(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	name := command.String("image")

	err := validateImageName(name)
	if err != nil {
		return err
	}

	images, err := imagesDirectory()
	if err != nil {
		return err
	}

	directory := filepath.Join(images, name)

	lock, err := lockImage(directory)
	if err != nil {
		return err
	}

	defer lock.Close()

	before, err := imageSize(ctx, directory)
	if err != nil {
		return err
	}

	disk, err := os.OpenFile(filepath.Join(directory, "disk.raw"), os.O_RDWR, 0)
	if err != nil {
		return err
	}

	defer disk.Close()

	log.Stepf("Cleaning image %q offline...\n", name)

	result, err := imageclean.Run(ctx, disk)
	closeErr := disk.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			log.Subln(err.Error())
		}

		return fmt.Errorf("clean image %q (%d entries removed): %w", name, result.Removed, err)
	}

	after, err := imageSize(ctx, directory)
	if err != nil {
		return err
	}

	log.Successf("Removed %d cache and temporary entries; freed %s inside the guest.\n", result.Removed, formatImageSize(result.FreedBytes))
	log.Subf("Reclaimed %s of host allocation (%s -> %s).\n", formatImageSize(max(0, before.allocated-after.allocated)), formatImageSize(before.allocated), formatImageSize(after.allocated))

	return nil
}
