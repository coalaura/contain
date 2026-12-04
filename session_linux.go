//go:build linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

func newSessionPipe() (*os.File, *os.File, error) {
	return os.Pipe()
}

func configureSupervisor(cmd *exec.Cmd, lifetime, ready *os.File) error {
	signal.Ignore(syscall.SIGPIPE)

	cmd.Args = append([]string{cmd.Path, supervisorArgument, "3", "4"}, os.Args[1:]...)
	cmd.ExtraFiles = []*os.File{lifetime, ready}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	return nil
}

func protectSessionPipe(handle uintptr) error {
	unix.CloseOnExec(int(handle))

	return unix.SetNonblock(int(handle), true)
}

func startSupervisor(cmd *exec.Cmd, lifetime, ready, input *os.File) error {
	return cmd.Start()
}

func isolateSupervisor() error {
	signal.Ignore(syscall.SIGPIPE)

	return nil
}

func startSessionProcess(cmd *exec.Cmd) (<-chan error, error) {
	var process sync.Mutex

	reaped := false

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}

	cmd.Cancel = func() error {
		process.Lock()
		defer process.Unlock()

		if reaped {
			return os.ErrProcessDone
		}

		err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if errors.Is(err, unix.ESRCH) {
			return os.ErrProcessDone
		}

		return err
	}

	started := make(chan error, 1)
	done := make(chan error, 1)

	go func() {
		// PR_SET_PDEATHSIG watches the creating Linux thread, not the Go
		// process. Keep that thread alive and locked until the child is reaped.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		err := cmd.Start()
		started <- err

		if err != nil {
			return
		}

		// Observe exit without reaping: the PID/PGID cannot be reused before
		// remaining workers in the group have been killed.
		var info unix.Siginfo

		for {
			err = unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}

		process.Lock()
		unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		reaped = true
		process.Unlock()

		done <- cmd.Wait()
	}()

	err := <-started
	return done, err
}
