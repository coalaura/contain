//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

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
	var (
		process        sync.Mutex
		termination    time.Time
		terminationErr error
	)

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

		if termination.IsZero() {
			termination = time.Now()
		}

		err := killSessionGroup(cmd.Process.Pid)
		terminationErr = errors.Join(terminationErr, err)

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
			err = unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil)
			if errors.Is(err, unix.EINTR) {
				continue
			}

			process.Lock()
			timedOut := !termination.IsZero() && time.Since(termination) >= shutdownGrace
			process.Unlock()

			if err != nil || info.Signo != 0 {
				break
			}

			if timedOut {
				err = errors.New("OpenVMM did not exit after SIGKILL")

				break
			}

			time.Sleep(10 * time.Millisecond)
		}

		process.Lock()

		if err == nil {
			err = stopSessionGroup(cmd.Process.Pid)
		}

		err = errors.Join(terminationErr, err)

		// Disable cancellation before reaping or abandoning the child. Never
		// signal a numeric PGID after losing the unreaped leader's identity.
		reaped = true
		process.Unlock()

		if err != nil {
			done <- &processCleanupError{err: err}

			return
		}

		done <- cmd.Wait()
	}()

	err := <-started
	return done, err
}

func killSessionGroup(pid int) error {
	err := unix.Kill(-pid, unix.SIGKILL)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}

	return err
}

func stopSessionGroup(pid int) error {
	deadline := time.Now().Add(shutdownGrace)

	for {
		err := killSessionGroup(pid)
		if err != nil {
			return fmt.Errorf("kill OpenVMM process group: %w", err)
		}

		stopped, err := sessionGroupStopped(pid)
		if err != nil {
			return fmt.Errorf("confirm OpenVMM process group exit: %w", err)
		}

		if stopped {
			return nil
		}

		if !time.Now().Before(deadline) {
			return errors.New("OpenVMM workers did not exit after SIGKILL")
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func sessionGroupStopped(group int) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}

	for _, entry := range entries {
		pid, parseErr := strconv.Atoi(entry.Name())
		if parseErr != nil || pid == group {
			continue
		}

		pgid, groupErr := unix.Getpgid(pid)
		if errors.Is(groupErr, unix.ESRCH) {
			continue
		}

		if groupErr != nil {
			return false, groupErr
		}

		if pgid != group {
			continue
		}

		// pidfds become readable only after the entire thread group exits.
		// Zombies need not be reaped by us to have released their resources.
		descriptor, openErr := unix.PidfdOpen(pid, 0)
		if errors.Is(openErr, unix.ESRCH) {
			continue
		}

		if openErr != nil {
			return false, openErr
		}

		poll := []unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}

		_, pollErr := unix.Poll(poll, 0)

		unix.Close(descriptor)

		if pollErr != nil {
			return false, pollErr
		}

		if poll[0].Revents&(unix.POLLIN|unix.POLLHUP) == 0 {
			return false, nil
		}
	}

	return true, nil
}
