package cache

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
)

const (
	Runtime Mode = iota
	GuestStartup
	Offline
	Inspect
)

type Mode uint8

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
	State State
}

type State struct {
	Bytes    uint64
	Used     int64
	Modified int64
	Inode    uint64
}

// Root provides confined cache access. Entry hints must come from ReadDir for
// the same path; live filesystems must refresh metadata despite these hints.
// A nil hint always requests current metadata, including before eviction.
type Root interface {
	ReadDir(string, os.DirEntry) ([]os.DirEntry, error)
	Measure(string, os.DirEntry) (State, error)
	Remove(string) error
}

// CleanRoot applies the cache policy to a root protected by the caller's disk or Cargo locks.
func CleanRoot(root Root, store Store, capacity uint64, mode Mode) (Result, error) {
	return clean(root, store, capacity, mode, time.Now())
}

func clean(root Root, store Store, capacity uint64, mode Mode, now time.Time) (Result, error) {
	result := Result{Type: store.Name}

	maximum, target, err := store.Policy.Limits(capacity)
	if err != nil {
		return result, err
	}

	result.Target = target

	if store.Name == "zig" && mode == Runtime {
		return result, nil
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

	if mode == Inspect {
		return result, errors.New("cache exceeds startup budget")
	}

	slices.SortFunc(entries, compareCandidates)

	var invalidated bool

	for _, entry := range entries {
		if result.After <= target {
			break
		}

		if mode != Offline && !oldEnough(entry.State.Used, now) {
			continue
		}

		current, currentErr := root.Measure(entry.Path, nil)
		if errors.Is(currentErr, os.ErrNotExist) {
			continue
		}

		if currentErr != nil {
			return result, currentErr
		}

		if store.Name == "go" {
			current.Used = current.Modified
		}

		if current != entry.State {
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

		err = root.Remove(entry.Path)
		if err != nil {
			return result, err
		}

		result.After -= entry.State.Bytes
		result.Removed++
	}

	if result.After > target {
		if mode == Offline {
			result.Deferred = "changed entries retained"
		} else {
			result.Deferred = "recent or changed entries retained"
		}
	}

	return result, nil
}

func collect(root Root, kind string) ([]candidate, error) {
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

func appendCandidate(entries []candidate, root Root, path string, entry os.DirEntry, goCache bool) ([]candidate, error) {
	state, err := root.Measure(path, entry)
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

func oldEnough(used int64, now time.Time) bool {
	// Go only refreshes last-use mtimes hourly and requires a one-day grace
	// period for concurrent builds. Use the same conservative floor for Cargo.
	return used < now.Add(-25*time.Hour).UnixNano()
}
