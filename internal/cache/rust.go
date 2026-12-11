package cache

import (
	"errors"
	"os"
	"path"
	"strings"
)

func collectCargo(root Root) ([]candidate, error) {
	entries := make([]candidate, 0, 256)
	buckets := [...]string{"registry/cache", "registry/src", "git/checkouts"}

	for _, bucket := range buckets {
		namespaces, err := root.ReadDir(bucket, nil)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, err
		}

		for _, namespace := range namespaces {
			if !namespace.IsDir() {
				continue
			}

			directory := path.Join(bucket, namespace.Name())

			if bucket == "git/checkouts" {
				// Retain Git object databases so removed checkouts can be recreated.
				entries, err = appendCandidate(entries, root, directory, namespace, false)
				if err != nil {
					return nil, err
				}

				continue
			}

			children, childErr := root.ReadDir(directory, namespace)
			if childErr != nil {
				return nil, childErr
			}

			for _, child := range children {
				archive := bucket == "registry/cache" && child.Type().IsRegular() && strings.HasSuffix(child.Name(), ".crate")
				source := bucket == "registry/src" && child.IsDir()

				if !archive && !source {
					continue
				}

				entries, err = appendCandidate(entries, root, path.Join(directory, child.Name()), child, false)
				if err != nil {
					return nil, err
				}
			}
		}
	}

	return entries, nil
}
