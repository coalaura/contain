package network

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryOAuthLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}

	return err == nil, err
}

func protectOAuthFile(filename string) error {
	return os.Chmod(filename, 0600)
}
