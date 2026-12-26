package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	imagecreate "github.com/coalaura/contain/internal/create"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/urfave/cli/v3"
)

func create(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	if runtime.GOARCH != "amd64" {
		return errors.New("create currently requires an amd64 host")
	}

	name := command.String("image")

	err := image.ValidateName(name)
	if err != nil {
		return err
	}

	size, err := imagecreate.ParseDiskSize(command.String("size"))
	if err != nil {
		return fmt.Errorf("--size: %w", err)
	}

	install := imagecreate.Installation{
		Kernel: command.String("kernel"),
		Tools:  command.Bool("tools"),
		Agents: command.StringSlice("agents"),
	}

	err = install.Validate()
	if err != nil {
		return err
	}

	start := time.Now()
	sessionID := sessionlog.NewID()

	paths, err = appconfig.ResolvePaths()
	if err != nil {
		return err
	}

	directory := filepath.Join(paths.ImagesDirectory, name)

	err = requireNewImage(directory)
	if err != nil {
		return err
	}

	err = os.MkdirAll(filepath.Dir(directory), 0700)
	if err != nil {
		return err
	}

	lock, err := image.Lock(directory)
	if err != nil {
		return err
	}

	defer lock.Close()

	err = requireNewImage(directory)
	if err != nil {
		return err
	}

	staging, err := os.MkdirTemp(filepath.Dir(directory), ".image-*")
	if err != nil {
		return err
	}

	defer os.RemoveAll(staging)

	logConfig := sessionlog.Config{
		MaxSizeMiB: sessionlog.DefaultMaxSizeMiB,
	}

	output, err := sessionlog.New(paths.LogsDirectory, "contain-create-"+sessionID+".log", logConfig.MaxBytes())
	if err != nil {
		return fmt.Errorf("create installer log: %w", err)
	}

	log.Subf("Installer log: %s\n", output.Name())

	err = buildAlpine(ctx, staging, size, install, output)
	if err != nil {
		fmt.Fprintln(output, err)
	}

	closeErr := output.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		return fmt.Errorf("create Alpine image (log: %s): %w", output.Name(), err)
	}

	err = ctx.Err()
	if err != nil {
		return err
	}

	err = requireNewImage(directory)
	if err != nil {
		return err
	}

	err = os.Rename(staging, directory)
	if err != nil {
		return fmt.Errorf("publish Alpine image: %w", err)
	}

	took := time.Since(start).Round(time.Millisecond)

	log.Successf("Image %q created in %s.\n", name, took)

	log.Subf("Image: %s\n", directory)
	log.Subln("Login: root / alpine")
	log.Subf("Run with: contain --image %s\n", name)

	return nil
}

func buildAlpine(ctx context.Context, directory string, size int64, install imagecreate.Installation, output io.Writer) error {
	machine := appconfig.Default().Machine

	machine.Disk = filepath.Join(directory, "disk.raw")
	machine.Kernel = filepath.Join(directory, "netboot-kernel")
	machine.Initrd = filepath.Join(directory, "netboot-initramfs")

	modloop := filepath.Join(directory, "netboot-modloop")

	baseURL, publicCA, err := prepareAlpine(ctx, directory, size, &machine, modloop)
	if err != nil {
		return err
	}

	marker := "__CONTAIN_INSTALL_" + rand.Text() + ":"

	err = imagecreate.AppendInstaller(machine.Initrd, baseURL, marker, install, publicCA)
	if err != nil {
		return fmt.Errorf("prepare installer initramfs: %w", err)
	}

	if install.Tools {
		log.Subln("Including common development tools and dependencies.")
	}

	if len(install.Agents) > 0 {
		log.Subf("Installing coding agents: %s.\n", strings.Join(install.Agents, ", "))
	}

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Stepf("Installing Alpine with linux-%s in OpenVMM...", install.Kernel)

	err = installAlpine(ctx, &machine, modloop, marker, output)
	if err != nil {
		return err
	}

	timer.Step("Finalizing installed kernel and initramfs...")

	err = imagecreate.CollectBootFiles(directory)
	if err != nil {
		return err
	}

	err = os.Remove(machine.Kernel)
	if err != nil {
		return err
	}

	err = os.Remove(machine.Initrd)
	if err != nil {
		return err
	}

	return os.Remove(modloop)
}

func requireNewImage(directory string) error {
	_, err := os.Lstat(directory)
	if err == nil {
		return fmt.Errorf("image destination already exists: %s", directory)
	}

	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check image destination: %w", err)
	}

	return nil
}
