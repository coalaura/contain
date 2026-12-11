package cache

import (
	"errors"
	"os"
	"path"
)

func collectZig(root Root) ([]candidate, error) {
	entries := make([]candidate, 0, 128)
	buckets := [...]string{"o", "z", "b"}

	for _, bucket := range buckets {
		children, err := root.ReadDir(bucket, nil)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, err
		}

		for _, child := range children {
			if !hexName(child.Name(), 32) && !hexName(child.Name(), 64) {
				continue
			}

			entries, err = appendCandidate(entries, root, path.Join(bucket, child.Name()), child, false)
			if err != nil {
				return nil, err
			}
		}
	}

	return entries, nil
}

func clearZigManifests(root Root) error {
	entries, err := root.ReadDir("h", nil)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()

		manifest := hexName(name, 32) || (len(name) == 36 && name[32:] == ".txt" && hexName(name[:32], 32))
		if !manifest {
			continue
		}

		err = root.Remove(path.Join("h", name))
		if err != nil {
			return err
		}
	}

	return nil
}
