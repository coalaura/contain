package cache

import (
	"errors"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

func lockCargo(root *os.File) ([]*os.File, error) {
	locks := make([]*os.File, 0, 2)
	// This is Cargo's MutateExclusive protocol: mutation first, downloads second.
	// Never wait for a build or download, and keep both locks through deletion.
	names := [...]string{".package-cache-mutate", ".package-cache"}

	for _, name := range names {
		file, err := openRelative(root, name, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW)
		if err != nil {
			closeLocks(locks)

			return nil, err
		}

		locks = append(locks, file)

		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err != nil {
			closeLocks(locks)

			return nil, err
		}
	}

	return locks, nil
}

func collectCargo(root *os.File) ([]candidate, error) {
	entries := make([]candidate, 0, 256)
	buckets := [...]string{"registry/cache", "registry/src", "git/checkouts"}

	for _, bucket := range buckets {
		namespaces, err := readDirectory(root, bucket)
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
				entries, err = appendCandidate(entries, root, directory, false)
				if err != nil {
					return nil, err
				}

				continue
			}

			children, childErr := readDirectory(root, directory)
			if childErr != nil {
				return nil, childErr
			}

			for _, child := range children {
				archive := bucket == "registry/cache" && child.Type().IsRegular() && strings.HasSuffix(child.Name(), ".crate")
				source := bucket == "registry/src" && child.IsDir()

				if !archive && !source {
					continue
				}

				entries, err = appendCandidate(entries, root, path.Join(directory, child.Name()), false)
				if err != nil {
					return nil, err
				}
			}
		}
	}

	return entries, nil
}

func closeLocks(locks []*os.File) {
	for _, lock := range locks {
		lock.Close()
	}
}
