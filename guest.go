package main

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
)

const (
	guestAgentCommand  = "/run/initdc"
	guestHelperCommand = "mkdir -m 700 /run/initdc-setup && (set -o pipefail; /run/initdc --receive | tar -xf - -C /run/initdc-setup) && mv /run/initdc-setup/cache.json /run/initdc-cache.json && mv /run/initdc-setup/tmp.json /run/initdc-tmp.json"
	guestHelperCleanup = "rm -rf /run/initdc-setup"
)

type guestFile struct {
	name    string
	content []byte
	mode    int64
}

type guestFiles []guestFile

//go:embed network_guest.sh
var guestNetworkScript []byte

//go:embed snapshot_guest.sh
var guestSnapshotScript []byte

//go:generate go run ./guest/generate.go

//go:embed guest/guest-agent
var guestAgentBinary []byte

func (files guestFiles) stream(output io.Writer) error {
	archive := tar.NewWriter(output)

	for _, file := range files {
		if file.content == nil {
			continue
		}

		header := tar.Header{Name: file.name, Size: int64(len(file.content)), Mode: file.mode}

		err := archive.WriteHeader(&header)
		if err != nil {
			return err
		}

		_, err = archive.Write(file.content)
		if err != nil {
			return err
		}
	}

	return archive.Close()
}

func transferGuestData(ctx context.Context, listener *net.UnixListener, files guestFiles, snapshots []snapshot.Snapshot, command func() error) error {
	transfer, cancel := context.WithCancel(ctx)
	defer cancel()

	stop := context.AfterFunc(transfer, func() {
		listener.Close()
	})

	defer stop()

	done := make(chan error, 1)

	go func() {
		if files != nil {
			done <- sendGuestData(transfer, listener, files.stream)

			return
		}

		for index := range snapshots {
			item := &snapshots[index]

			err := sendGuestData(transfer, listener, item.Stream)
			if err != nil {
				done <- fmt.Errorf("snapshot %q: %w", item.HostPath, err)

				return
			}
		}

		done <- nil
	}()

	err := command()
	if err != nil {
		cancel()
	}

	transferErr := <-done
	if err != nil && errors.Is(transferErr, net.ErrClosed) {
		return err
	}

	return errors.Join(err, transferErr)
}

func sendGuestData(ctx context.Context, listener *net.UnixListener, stream func(io.Writer) error) error {
	// Each invocation of --receive connects once. Bound the wait separately
	// from the transfer so large snapshots can keep making progress.
	err := listener.SetDeadline(time.Now().Add(30 * time.Second))
	if err != nil {
		return err
	}

	socket, err := listener.AcceptUnix()
	if err != nil {
		return err
	}

	defer socket.Close()

	stop := context.AfterFunc(ctx, func() {
		socket.Close()
	})

	defer stop()

	return sessionwire.SendBootstrap(socket, stream)
}

func initializeGuestNetwork(ctx context.Context, con *console, credentials guestCredentials) error {
	mode := config.Machine.Network.Mode
	command := "bash /run/initdc-setup/network.sh " + shellQuote(mode) + " " + sessionwire.NetworkDNS

	if credentials.command != "" {
		command += " && " + credentials.command
	}

	// Credentials are sourced into the login shell for subsequent guest services.
	command = "if " + command + "; then " + guestHelperCleanup + "; else " + guestHelperCleanup + "; false; fi"

	if mode != "closed" {
		command += " && export NODE_EXTRA_CA_CERTS=/usr/local/share/ca-certificates/platform-trust-root.crt"
	}

	if imageOwner == nil {
		if mode == "closed" {
			command += " && ip link set lo up"
		} else {
			command += " && " + guestAgentCommand + " --network"
		}
	}

	output, err := con.runShellOutput(ctx, command)
	if err != nil {
		return fmt.Errorf("initialize guest networking: %w", err)
	}

	if credentials.command != "" {
		warnGuestCredentials(output)
	}

	return nil
}

func startGuestServices(ctx context.Context, con *console, address string, logger *slog.Logger, skipCacheStartup bool) (func(), error) {
	command := guestAgentCommand + " --services"
	timeout := 30 * time.Second

	listener, err := listenGuest(address)
	if err != nil {
		logger.Warn("health_unavailable", "error", err)
	} else {
		defer listener.Close()

		command += " health"
	}

	if config.Machine.Cache.Enabled {
		command += " cache"

		if skipCacheStartup {
			command += " skip-cache-startup"
		} else {
			// Allow the guest to report its own maintenance timeout over the console.
			timeout = cache.StartupTimeout + 10*time.Second
		}
	}

	if imageOwner != nil {
		command += fmt.Sprintf(" sessions %d", imageOwner.firstBus)
	}

	output, err := con.runShellOutputTimeout(ctx, command, timeout)
	if err != nil {
		return nil, fmt.Errorf("start guest services: %w", err)
	}

	if listener == nil {
		return func() {}, nil
	}

	if bytes.Contains(output, []byte(sessionwire.HealthErrorPrefix)) {
		logger.Warn("health_unavailable", "error", string(output))

		return func() {}, nil
	}

	control, err := acceptGuest(ctx, listener)
	if err != nil {
		logger.Warn("health_unavailable", "error", err)

		return func() {}, nil
	}

	return startGuestHealth(ctx, control, logger), nil
}

func listenGuest(address string) (*net.UnixListener, error) {
	return net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
}

func acceptGuest(ctx context.Context, listener *net.UnixListener) (*net.UnixConn, error) {
	stop := context.AfterFunc(ctx, func() {
		listener.Close()
	})

	defer stop()

	// Service readiness follows connect, so the socket should already be queued.
	listener.SetDeadline(time.Now().Add(5 * time.Second))

	return listener.AcceptUnix()
}

func prepareGuestHelper(publicCA []byte, credentials guestCredentials, mounts []sessionwire.Mount) (guestFiles, error) {
	cacheConfig, err := json.Marshal(config.Machine.Cache)
	if err != nil {
		return nil, fmt.Errorf("encode cache policy: %w", err)
	}

	tmpConfig, err := json.Marshal(sessionwire.Frame{Tmp: guestTemporaryPolicy(), Mounts: mounts})
	if err != nil {
		return nil, fmt.Errorf("encode temporary storage policy: %w", err)
	}

	files := guestFiles{
		{name: "platform-trust-root.crt", content: publicCA, mode: 0644},
		{name: "credentials.sh", content: guestCredentialsScript, mode: 0600},
		{name: "auth-import.json", content: credentials.imports, mode: 0600},
		{name: "auth.json", content: credentials.auth, mode: 0600},
		{name: "config.json", content: credentials.configuration, mode: 0600},
		{name: "network.sh", content: guestNetworkScript, mode: 0600},
		{name: "snapshot.sh", content: guestSnapshotScript, mode: 0600},
		{name: "shutdown.sh", content: guestShutdownSetupScript, mode: 0600},
		{name: "cache.json", content: cacheConfig, mode: 0600},
		{name: "tmp.json", content: tmpConfig, mode: 0600},
	}

	if config.Machine.GPU {
		files = append(files, guestFile{name: "gpu.tar.gz", content: gpuArchive, mode: 0600})
	}

	return files, nil
}
