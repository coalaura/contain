package main

import (
	"errors"
	"os"

	"github.com/coalaura/contain/internal/opencode"
	"golang.org/x/sys/unix"
)

const codexLogin = `{"auth_mode":"apikey","OPENAI_API_KEY":"` + opencode.Token + `"}` + "\n"

func provisionCodex(directory string) error {
	filename := directory + "/auth.json"

	_, err := os.Lstat(filename)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = os.MkdirAll(directory, 0700)
	if err != nil {
		return err
	}

	// Keep the inode anonymous until the login is complete. Even a killed
	// helper leaves nothing for Codex or the next boot to mistake for a login.
	descriptor, err := unix.Open(directory, unix.O_TMPFILE|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}

	file := os.NewFile(uintptr(descriptor), directory)
	defer file.Close()

	_, err = file.WriteString(codexLogin)
	if err != nil {
		return err
	}

	err = file.Sync()
	if err != nil {
		return err
	}

	// Linkat never replaces a file or follows a symlink created in the meantime.
	err = unix.Linkat(descriptor, "", unix.AT_FDCWD, filename, unix.AT_EMPTY_PATH)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}

	return err
}
