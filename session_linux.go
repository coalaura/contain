//go:build linux

package main

import (
	"errors"
	"fmt"
	"math"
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

const processShutdownGrace = shutdownGrace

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

func startSessionProcess(cmd *exec.Cmd, exited chan<- struct{}) (<-chan error, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	var (
		process        sync.Mutex
		termination    time.Time
		terminationErr error
	)

	reaped := false
	pidfd := -1

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
		PidFD:     &pidfd,
	}

	cmd.Cancel = func() error {
		process.Lock()
		defer process.Unlock()

		if reaped {
			return os.ErrProcessDone
		}

		if termination.IsZero() {
			termination = time.Now()
			_, terminationErr = writer.Write([]byte{1})
		}

		err := killSessionGroup(cmd.Process.Pid)
		terminationErr = errors.Join(terminationErr, err)

		return err
	}

	started := make(chan error, 1)
	done := make(chan error, 1)

	go func() {
		defer reader.Close()
		defer writer.Close()

		// PR_SET_PDEATHSIG watches the creating Linux thread, not the Go
		// process. Keep that thread alive and locked until the child is reaped.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		err := cmd.Start()
		started <- err

		if err != nil {
			return
		}

		if pidfd >= 0 {
			defer unix.Close(pidfd)
		}

		// pidfd readiness observes exit without reaping: the PID/PGID cannot
		// be reused before remaining workers in the group have been killed.
		err = waitSessionProcess(pidfd, reader, &process, &termination)
		if err == nil {
			close(exited)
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

	err = <-started
	return done, err
}

func waitSessionProcess(pidfd int, canceled *os.File, mutex *sync.Mutex, termination *time.Time) error {
	if pidfd < 0 {
		return errors.New("OpenVMM pidfd is unavailable")
	}

	poll := []unix.PollFd{
		{Fd: int32(pidfd), Events: unix.POLLIN},
		{Fd: int32(canceled.Fd()), Events: unix.POLLIN},
	}

	for {
		timeout := -1

		mutex.Lock()

		if !termination.IsZero() {
			remaining := max(processShutdownGrace-time.Since(*termination), 0)
			timeout = int((remaining + time.Millisecond - 1) / time.Millisecond)
		}

		mutex.Unlock()

		count, err := unix.Poll(poll, timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return fmt.Errorf("wait for OpenVMM: %w", err)
		}

		if poll[0].Revents&unix.POLLIN != 0 {
			return nil
		}

		if count == 0 {
			return errors.New("OpenVMM did not exit after SIGKILL")
		}

		if poll[0].Revents != 0 || poll[1].Revents & ^int16(unix.POLLIN) != 0 {
			return errors.New("unexpected OpenVMM wait events")
		}

		// The cancellation byte is only a wakeup. Stop watching it and use
		// the original termination deadline for the remaining pidfd wait.
		if poll[1].Revents != 0 {
			poll[1].Fd = -1
		}
	}
}

func killSessionGroup(pid int) error {
	err := unix.Kill(-pid, unix.SIGKILL)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}

	return err
}

func stopSessionGroup(pid int) error {
	deadline := time.Now().Add(processShutdownGrace)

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
