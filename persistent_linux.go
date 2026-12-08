package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureImageSupervisor(command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	return nil
}

func restrictSessionDirectory(directory string) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("session directory must be a real directory owned by the current user")
	}

	return os.Chmod(directory, 0700)
}
