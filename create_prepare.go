package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	imagecreate "github.com/coalaura/contain/internal/create"
	"github.com/coalaura/contain/internal/network"
)

func prepareAlpine(ctx context.Context, directory string, size int64, machine *appconfig.Machine, modloop string) (string, []byte, error) {
	err := ctx.Err()
	if err != nil {
		return "", nil, err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var (
		workers  sync.WaitGroup
		baseURL  string
		publicCA []byte
	)

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Stepf("Creating ext4 disk (%d bytes) and private network CA...", size)

	// Fixed fan-out: disk and CA work alongside at most three ISO range downloads.
	workers.Go(func() {
		err := imagecreate.CreateDisk(machine.Disk, size)
		if err != nil {
			cancel(err)
		}
	})

	workers.Go(func() {
		authority, err := network.LoadAuthority(directory)
		if err != nil {
			cancel(fmt.Errorf("prepare network CA: %w", err))

			return
		}

		publicCA = authority.PublicCertificate()
	})

	workers.Go(func() {
		var err error

		baseURL, err = downloadAlpine(ctx, machine, modloop)
		if err != nil {
			cancel(err)
		}
	})

	// Formatting and CA creation cannot be interrupted; join before staging cleanup.
	workers.Wait()

	err = context.Cause(ctx)
	if err != nil {
		return "", nil, err
	}

	return baseURL, publicCA, nil
}

func downloadAlpine(ctx context.Context, machine *appconfig.Machine, modloop string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Minute}

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Step("Resolving latest stable Alpine release...")

	release, err := imagecreate.ResolveAlpine(ctx, client)
	if err != nil {
		return "", err
	}

	archive := filepath.Join(filepath.Dir(machine.Kernel), "netboot.iso")

	timer.Stepf("Downloading Alpine %s boot environment...", release.Version)

	err = imagecreate.DownloadAlpine(ctx, client, &release, archive)
	if err != nil {
		return "", err
	}

	err = imagecreate.ExtractNetboot(archive, machine.Kernel, machine.Initrd, modloop)
	if err != nil {
		return "", err
	}

	err = os.Remove(archive)
	if err != nil {
		return "", err
	}

	return imagecreate.AlpineMirror + "/" + release.Branch, nil
}
