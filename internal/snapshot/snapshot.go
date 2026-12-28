package snapshot

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/pathutil"
)

type Config struct {
	Host  string `yaml:"host"`
	Guest string `yaml:"guest"`
}

type Snapshot struct {
	HostPath  string
	GuestPath string
	Directory bool
}

func (item *Snapshot) Stream(output io.Writer) error {
	if item.Directory {
		return archiveDirectory(item.HostPath, output)
	}

	input, err := os.Open(item.HostPath)
	if err != nil {
		return err
	}

	defer input.Close()

	info, err := input.Stat()
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() {
		return errors.New("source must be a regular file")
	}

	_, err = io.CopyN(output, input, info.Size())
	return err
}

func Resolve(configured []Config, mounts []mount.Mount) ([]Snapshot, error) {
	snapshots := make([]Snapshot, 0, len(configured))

	for index := range configured {
		snapshot := &configured[index]

		target, err := pathutil.Guest(snapshot.Guest)
		if err != nil {
			return nil, fmt.Errorf("snapshots[%d].guest: %w", index, err)
		}

		if target == "/workspace" || target == "/projects" {
			return nil, fmt.Errorf("snapshots[%d].guest cannot replace %s; choose a subdirectory or file", index, target)
		}

		if guestPathsOverlap(target, pathutil.GuestTemporary) {
			return nil, fmt.Errorf("snapshots[%d].guest %q overlaps Contain temporary storage", index, target)
		}

		for previous := range snapshots {
			other := snapshots[previous].GuestPath
			if guestPathsOverlap(target, other) {
				return nil, fmt.Errorf("snapshots[%d].guest overlaps snapshot destination %q", index, other)
			}
		}

		for mountIndex := range mounts {
			mounted := mounts[mountIndex].GuestPath
			if guestPathsOverlap(target, mounted) {
				return nil, fmt.Errorf("snapshots[%d].guest overlaps host mount %q", index, mounted)
			}
		}

		host, err := pathutil.Host(snapshot.Host)
		if err != nil {
			return nil, fmt.Errorf("snapshots[%d].host: %w", index, err)
		}

		info, err := os.Stat(host)
		if err != nil {
			return nil, fmt.Errorf("snapshots[%d].host: %w", index, err)
		}

		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil, fmt.Errorf("snapshots[%d].host must be a regular file or directory", index)
		}

		snapshots = append(snapshots, Snapshot{HostPath: host, GuestPath: target, Directory: info.IsDir()})
	}

	return snapshots, nil
}

func guestPathsOverlap(first, second string) bool {
	return first == second || pathutil.GuestWithin(first, second) || pathutil.GuestWithin(second, first)
}
