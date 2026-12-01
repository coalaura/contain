package main

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"github.com/coalaura/contain/internal/snapshot"
)

//go:embed snapshot_guest.sh
var guestSnapshotScript string

// Omit indentation tabs to avoid triggering completion in the login shell.
var guestSnapshotCommandPrefix = "bash -c " + shellQuote(strings.ReplaceAll(guestSnapshotScript, "\t", "")) + " contain"

func copyGuestSnapshots(ctx context.Context, con *console, snapshots []snapshot.Snapshot) error {
	if len(snapshots) == 0 {
		return nil
	}

	err := con.runShell(ctx, guestSnapshotCommand(snapshots))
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
