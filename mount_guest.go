package main

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"github.com/coalaura/contain/internal/mount"
)

const guestMountCommandPrefix = "bash /run/contain-mount.sh"

//go:embed mount_guest.sh
var guestMountScript []byte

func mountGuestFilesystems(ctx context.Context, con *console, mounts []mount.Mount, fuseWorkspace bool) error {
	err := con.runShell(ctx, guestMountCommand(mounts, fuseWorkspace))
	if err != nil {
		return fmt.Errorf("prepare guest mounts: %w", err)
	}

	return nil
}

func guestMountCommand(mounts []mount.Mount, fuseWorkspace bool) string {
	size := len(guestMountCommandPrefix)

	for index := range mounts {
		mount := &mounts[index]
		size += len(mount.GuestPath) + len(mount.ParentPath) + 3*(strings.Count(mount.GuestPath, "'")+strings.Count(mount.ParentPath, "'")) + len(mount.Tag) + 14
	}

	var command strings.Builder

	command.Grow(size)
	command.WriteString(guestMountCommandPrefix)

	// Children precede their parents for rollback and shutdown cleanup.
	for index := len(mounts) - 1; index >= 0; index-- {
		mount := &mounts[index]

		// Keep each mount on its own input line to stay within terminal line limits.
		command.WriteString(" \\\n")
		command.WriteString(shellQuote(mount.GuestPath))
		command.WriteByte(' ')

		if index == 0 && fuseWorkspace {
			command.WriteString("contain_fuse")
		} else {
			command.WriteString(shellQuote(mount.Tag))
		}

		if mount.Readonly {
			command.WriteString(" ro")
		} else {
			command.WriteString(" rw")
		}

		command.WriteByte(' ')
		command.WriteString(shellQuote(mount.ParentPath))
	}

	return command.String()
}
