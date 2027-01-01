package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const supervisorRefused = syscall.ECONNREFUSED

func configureViewer(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func configureImageSupervisor(command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	return nil
}

func checkSessionDirectory(directory string, restrict bool) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("session directory must be a real directory owned by the current user")
	}

	if restrict {
		return os.Chmod(directory, 0700)
	}

	if info.Mode().Perm()&0077 != 0 {
		return errors.New("session directory is not private")
	}

	return nil
}
