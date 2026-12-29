package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

func replaceDirectory(staged, target string) error {
	// Both names are siblings. Never unlink the old tree before the new one is in place.
	err := unix.Renameat2(unix.AT_FDCWD, staged, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EEXIST) {
		return err
	}

	return unix.Renameat2(unix.AT_FDCWD, staged, unix.AT_FDCWD, target, unix.RENAME_EXCHANGE)
}
