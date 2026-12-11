package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/coalaura/contain/internal/image"
	"github.com/urfave/cli/v3"
)

func listImages(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	directory, err := image.Directory()
	if err != nil {
		return err
	}

	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		_, err = fmt.Fprintln(command.Writer, "No images found.")
		return err
	}

	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}

	writer := tabwriter.NewWriter(command.Writer, 0, 4, 2, ' ', 0)
	count := 0

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()

		err = image.ValidateName(name)
		if err != nil {
			continue
		}

		imageDirectory := filepath.Join(directory, name)

		size, err := image.Size(ctx, imageDirectory)
		if err != nil {
			return fmt.Errorf("image %q: %w", name, err)
		}

		if count == 0 {
			_, err = fmt.Fprintln(writer, "IMAGE\tSIZE\tALLOCATED\tALPINE\tKERNEL\tSTATUS")
			if err != nil {
				return err
			}
		}

		alpine := image.AlpineVersion(filepath.Join(imageDirectory, "disk.raw"))
		kernel := image.KernelVersion(filepath.Join(imageDirectory, "vmlinuz-virt"))
		status := image.Status(imageDirectory)

		_, err = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n", name, image.FormatSize(size.Logical), image.FormatSize(size.Allocated), alpine, kernel, status)
		if err != nil {
			return err
		}

		count++
	}

	if count == 0 {
		_, err = fmt.Fprintln(writer, "No images found.")
		if err != nil {
			return err
		}
	}

	return writer.Flush()
}

func removeImage(ctx context.Context, command *cli.Command) error {
	if command.NArg() != 1 {
		return errors.New("expected one image name: contain remove NAME")
	}

	name := command.Args().First()

	err := image.ValidateName(name)
	if err != nil {
		return err
	}

	directory, err := image.Directory()
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(directory)
	if err != nil {
		return fmt.Errorf("open image store: %w", err)
	}

	defer root.Close()

	lock, err := image.Lock(filepath.Join(directory, name))
	if err != nil {
		return err
	}

	defer lock.Close()

	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("image %q: %w", name, err)
	}

	if !info.IsDir() {
		return fmt.Errorf("image %q is not a directory", name)
	}

	err = confirmImageRemoval(ctx, command.Reader, command.Writer, name)
	if err != nil {
		return err
	}

	current, err := root.Lstat(name)
	if err != nil {
		return err
	}

	if !os.SameFile(info, current) {
		return errors.New("image changed during confirmation; removal canceled")
	}

	err = ctx.Err()
	if err != nil {
		return err
	}

	err = root.RemoveAll(name)
	if err != nil {
		return fmt.Errorf("remove image %q: %w", name, err)
	}

	_, err = fmt.Fprintf(command.Writer, "Removed image %q.\n", name)
	return err
}

func imageFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:    "image",
		Aliases: []string{"i"},
		Usage:   "Image `NAME` in ~/.local/contain/images",
		Value:   image.DefaultName,
	}
}

func confirmImageRemoval(ctx context.Context, input io.Reader, output io.Writer, name string) error {
	err := ctx.Err()
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(output, "Permanently delete image %q and all its files?\nType %q to confirm: ", name, name)
	if err != nil {
		return err
	}

	result := make(chan error, 1)

	go func() {
		scanner := bufio.NewScanner(input)
		if !scanner.Scan() {
			err := scanner.Err()
			if err != nil {
				result <- fmt.Errorf("read confirmation: %w", err)

				return
			}

			result <- errors.New("no confirmation received; removal canceled")

			return
		}

		if scanner.Text() != name {
			result <- errors.New("image name did not match; removal canceled")

			return
		}

		result <- nil
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err = <-result:
		return err
	}
}
