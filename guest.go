package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/sessionwire"
)

const (
	guestToolsTag      = "system-tools"
	guestAgentCommand  = "/run/guest-agent"
	guestHelperCommand = "mkdir -p /run/contain-guest && mount -t virtiofs -o ro " + guestToolsTag + " /run/contain-guest && cp /run/contain-guest/cache.json /run/contain-cache.json && cp /run/contain-guest/tmp.json /run/contain-tmp.json && cp /run/contain-guest/guest-agent " + guestAgentCommand + " && chmod 700 " + guestAgentCommand
	guestHelperCleanup = "umount /run/contain-guest && rmdir /run/contain-guest && " + guestAgentCommand + " --session-detach " + guestToolsTag
)

type guestFile struct {
	name    string
	content []byte
	mode    fs.FileMode
}

//go:embed network_guest.sh
var guestNetworkScript []byte

//go:embed snapshot_guest.sh
var guestSnapshotScript []byte

//go:generate go run ./guest/generate.go

//go:embed guest/guest-agent
var guestAgentBinary []byte

func initializeGuestNetwork(ctx context.Context, con *console, credentials guestCredentials) error {
	mode := config.Machine.Network.Mode
	command := "bash /run/contain-guest/network.sh " + shellQuote(mode)

	if credentials.command != "" {
		command += " && " + credentials.command
	}

	command += " && " + guestHelperCleanup

	if mode != "closed" {
		command += " && export NODE_EXTRA_CA_CERTS=/usr/local/share/ca-certificates/contain.crt"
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

	control, err := ConnectConsole(ctx, address, io.Discard)
	if err != nil {
		logger.Warn("health_unavailable", "error", err)
	} else {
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
		if control != nil {
			control.Close()
		}

		return nil, fmt.Errorf("start guest services: %w", err)
	}

	if control == nil {
		return func() {}, nil
	}

	if bytes.Contains(output, []byte("CONTAIN_HEALTH_ERROR:")) {
		control.Close()

		logger.Warn("health_unavailable", "error", string(output))

		return func() {}, nil
	}

	return startGuestHealth(ctx, control, logger), nil
}

func prepareGuestHelper(imageDirectory string, publicCA []byte, credentials guestCredentials, mounts []sessionwire.Mount) (string, error) {
	cacheConfig, err := json.Marshal(config.Machine.Cache)
	if err != nil {
		return "", fmt.Errorf("encode cache policy: %w", err)
	}

	tmpConfig, err := json.Marshal(sessionwire.Frame{Tmp: guestTemporaryPolicy(), Mounts: mounts})
	if err != nil {
		return "", fmt.Errorf("encode temporary storage policy: %w", err)
	}

	directory, err := os.MkdirTemp(imageDirectory, "contain-guest-*")
	if err != nil {
		return "", fmt.Errorf("create guest helper directory: %w", err)
	}

	files := [...]guestFile{
		{name: "guest-agent", content: guestAgentBinary, mode: 0600},
		{name: "contain.crt", content: publicCA, mode: 0644},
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

	for _, file := range files {
		if file.content == nil {
			continue
		}

		err = os.WriteFile(filepath.Join(directory, file.name), file.content, file.mode)
		if err != nil {
			os.RemoveAll(directory)

			return "", fmt.Errorf("write guest helper file %s: %w", file.name, err)
		}
	}

	return directory, nil
}
