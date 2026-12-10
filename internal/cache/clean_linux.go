package cache

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

type Result struct {
	Type     string
	Before   uint64
	After    uint64
	Target   uint64
	Removed  int
	Deferred string
}

type candidate struct {
	Path  string
	State tree
}

func Capacity() (uint64, error) {
	var status unix.Statfs_t

	err := unix.Statfs("/", &status)
	if err != nil {
		return 0, err
	}

	return status.Blocks * uint64(status.Bsize), nil
}

func Clean(store Store, capacity uint64, startup bool) (Result, error) {
	return clean(store, capacity, startup, time.Now())
}

func clean(store Store, capacity uint64, startup bool, now time.Time) (Result, error) {
	result := Result{Type: store.Name}

	maximum, target, err := store.Policy.Limits(capacity)
	if err != nil {
		return result, err
	}

	result.Target = target

	if store.Name == "zig" && !startup {
		return result, nil
	}

	root, err := openStore(store.Path)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}

	if err != nil {
		return result, err
	}

	defer root.Close()

	if store.Name == "rust" {
		locks, lockErr := lockCargo(root)
		if errors.Is(lockErr, unix.EWOULDBLOCK) {
			result.Deferred = "Cargo cache is in use"

			return result, nil
		}

		if lockErr != nil {
			return result, lockErr
		}

		defer closeLocks(locks)
	}

	entries, err := collect(root, store.Name)
	if err != nil {
		return result, err
	}

	for _, entry := range entries {
		result.Before += entry.State.Bytes
	}

	result.After = result.Before
	if result.Before <= maximum {
		return result, nil
	}

	slices.SortFunc(entries, compareCandidates)

	var invalidated bool

	for _, entry := range entries {
		if result.After <= target {
			break
		}

		if !oldEnough(entry.State.Used, now) {
			continue
		}

		current, currentErr := measure(root, entry.Path)
		if errors.Is(currentErr, os.ErrNotExist) {
			continue
		}

		if currentErr != nil {
			return result, currentErr
		}

		if store.Name == "go" {
			current.Used = current.Modified
		}

		if current != entry.State || !oldEnough(current.Used, now) {
			continue
		}

		if store.Name == "zig" && !invalidated {
			// Zig manifests can report a hit without checking that output files
			// still exist. Invalidate them before pruning outputs, only at boot.
			err = clearZigManifests(root)
			if err != nil {
				return result, err
			}

			invalidated = true
		}

		err = removeEntry(root, entry.Path)
		if err != nil {
			return result, err
		}

		result.After -= entry.State.Bytes
		result.Removed++
	}

	if result.After > target {
		result.Deferred = "recent or changed entries retained"
	}

	return result, nil
}

func collect(root *os.File, kind string) ([]candidate, error) {
	switch kind {
	case "go":
		return collectGo(root)
	case "zig":
		return collectZig(root)
	case "rust":
		return collectCargo(root)
	default:
		return nil, fmt.Errorf("unknown cache type %q", kind)
	}
}

func appendCandidate(entries []candidate, root *os.File, path string, goCache bool) ([]candidate, error) {
	state, err := measure(root, path)
	if errors.Is(err, os.ErrNotExist) {
		return entries, nil
	}

	if err != nil {
		return entries, err
	}

	if goCache {
		state.Used = state.Modified
	}

	return append(entries, candidate{Path: path, State: state}), nil
}

func compareCandidates(first, second candidate) int {
	order := cmp.Compare(first.State.Used, second.State.Used)
	if order != 0 {
		return order
	}

	return cmp.Compare(first.Path, second.Path)
}
