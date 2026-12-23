//go:build linux

package main

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func stopFuseSocket(socket uintptr) {
	unix.Shutdown(int(socket), unix.SHUT_RDWR)
}

func newSessionPipe() (*os.File, *os.File, error) {
	return os.Pipe()
}

func configureSupervisor(cmd *exec.Cmd, lifetime, ready *os.File) error {
	signal.Ignore(syscall.SIGPIPE)

	cmd.Args = append([]string{cmd.Path, supervisorArgument, "3", "4", sessionColorArgument()}, os.Args[1:]...)
	cmd.ExtraFiles = []*os.File{lifetime, ready}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	return nil
}

func protectSessionPipe(handle uintptr) error {
	if handle < 3 || handle > math.MaxInt32 {
		return fmt.Errorf("invalid session pipe descriptor: %d", handle)
	}

	fd := int(handle)

	unix.CloseOnExec(fd)

	return unix.SetNonblock(fd, true)
}

func startSupervisor(cmd *exec.Cmd, lifetime, ready, input *os.File) error {
	return cmd.Start()
}

func isolateSupervisor() error {
	signal.Ignore(syscall.SIGPIPE)

	return nil
}
