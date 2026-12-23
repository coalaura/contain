package main

import (
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
)

func guestShares(mounts []mount.Mount) []sessionwire.Mount {
	shares := make([]sessionwire.Mount, len(mounts))

	for index := range mounts {
		share := &mounts[index]
		shares[index] = sessionwire.Mount{Tag: share.Tag, Path: share.GuestPath, Readonly: share.Readonly}
	}

	return shares
}

func validateNetworkShares(mounts []mount.Mount, snapshots []snapshot.Snapshot) error {
	guestPaths := make([]string, 0, len(mounts)+len(snapshots))

	for index := range mounts {
		guestPaths = append(guestPaths, mounts[index].GuestPath)
	}

	for index := range snapshots {
		guestPaths = append(guestPaths, snapshots[index].GuestPath)
	}

	err := config.Machine.Cache.ValidatePaths(guestPaths, "guest shares")
	if err != nil {
		return err
	}

	directories := make([]string, len(mounts))
	sources := make([]string, len(snapshots))

	for index := range mounts {
		directories[index] = mounts[index].HostPath
	}

	for index := range snapshots {
		sources[index] = snapshots[index].HostPath
	}

	return network.ValidateShares(paths.DataDirectory, config.Machine.Directory, directories, sources)
}
