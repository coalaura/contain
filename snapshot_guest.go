package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/coalaura/contain/internal/snapshot"
)

const guestSnapshotCommandPrefix = "bash /run/contain-guest/snapshot.sh"

func copyGuestSnapshots(ctx context.Context, con *console, snapshots []snapshot.Snapshot) error {
	if len(snapshots) == 0 {
		return nil
	}

	// The stream has its own idle timeout. Allow time for extraction and
	// replacement of large trees while still bounding the shell command.
	_, err := con.runShellOutputTimeout(ctx, guestSnapshotCommand(snapshots), 30*time.Minute)
	if err != nil {
		return fmt.Errorf("copy guest snapshots: %w", err)
	}

	return nil
}

func guestSnapshotCommand(snapshots []snapshot.Snapshot) string {
	size := len(guestSnapshotCommandPrefix)

	for index := range snapshots {
		target := snapshots[index].GuestPath
		size += len(target) + 3*strings.Count(target, "'") + 16
	}

	var command strings.Builder

	command.Grow(size)

	command.WriteString(guestSnapshotCommandPrefix)

	for index := range snapshots {
		command.WriteString(" \\\n")

		if snapshots[index].Directory {
			command.WriteString("directory ")
		} else {
			command.WriteString("file ")
		}

		command.WriteString(shellQuote(snapshots[index].GuestPath))
	}

	return command.String()
}
