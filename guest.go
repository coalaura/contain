package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/sessionwire"
)

const (
	guestResizeCommand = "/run/contain-resize"
	guestAuthInput     = " </run/contain-guest/auth-import.json"
	guestHelperCommand = "mkdir -p /run/contain-guest && mount -t virtiofs -o ro contain_guest /run/contain-guest && cp /run/contain-guest/cache.json /run/contain-cache.json && cp /run/contain-guest/tmp.json /run/contain-tmp.json && cp /run/contain-guest/resize /run/contain-resize && chmod 700 /run/contain-resize"
	guestHelperCleanup = "umount /run/contain-guest && rmdir /run/contain-guest && " + guestResizeCommand + " --session-detach contain_guest"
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

//go:embed guest/resize
var guestResizeBinary []byte

func initializeGuestNetwork(ctx context.Context, con *console) error {
	mode := config.Machine.Network.Mode
	command := "bash /run/contain-guest/network.sh " + shellQuote(mode)

	if config.Machine.Network.InspectHTTPS() {
		if !session.plain {
			command += " && " + guestResizeCommand + " --opencode" + guestAuthInput
		} else if imageOwner != nil {
			// A shared VM can receive regular joins. Try once before any session
			// starts, but keep a broken CLI from blocking the recovery shell.
			output, err := con.runShellOutput(ctx, "if "+guestResizeCommand+" --opencode-timeout"+guestAuthInput+"; then echo ready; fi")
			if err != nil {
				return fmt.Errorf("check guest OpenCode credentials: %w", err)
			}

			imageOwner.authFailed = string(output) != "ready"
		}
	}

	command += " && " + guestHelperCleanup

	if mode != "closed" {
		command += " && export NODE_EXTRA_CA_CERTS=/usr/local/share/ca-certificates/contain.crt"
	}

	if imageOwner == nil {
		if mode == "closed" {
			command += " && ip link set lo up"
		} else {
			command += " && " + guestResizeCommand + " --network"
		}
	}

	err := con.runShell(ctx, command)
	if err != nil {
		return fmt.Errorf("initialize guest networking: %w", err)
	}

	return nil
}

func prepareGuestHelper(imageDirectory string, publicCA, imports []byte, cacheMaintained bool, mounts []sessionwire.Mount) (string, error) {
	cacheConfig, err := json.Marshal(cache.StartupConfig{Config: config.Machine.Cache, Maintained: cacheMaintained})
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
		{name: "resize", content: guestResizeBinary, mode: 0600},
		{name: "contain.crt", content: publicCA, mode: 0644},
		{name: "auth-import.json", content: imports, mode: 0600},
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
