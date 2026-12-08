package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

type guestSession struct {
	command *exec.Cmd
	input   *os.File
	writer  sessionwire.Writer
	done    chan struct{}
	closing bool
}

type guestBroker struct {
	mutex    sync.Mutex
	sessions map[string]*guestSession
	output   sessionwire.Writer
}

func (broker *guestBroker) start(frame sessionwire.Frame) {
	broker.mutex.Lock()

	if broker.sessions[frame.ID] != nil || len(broker.sessions) >= 24 {
		broker.mutex.Unlock()

		broker.output.Write(sessionwire.Frame{Kind: "cleaned", ID: frame.ID, Error: "guest session limit or duplicate ID"})

		return
	}

	child := &guestSession{done: make(chan struct{})}
	broker.sessions[frame.ID] = child

	broker.mutex.Unlock()

	go broker.run(child, frame)
}

func (broker *guestBroker) run(child *guestSession, frame sessionwire.Frame) {
	status := 1

	err := broker.launch(child, frame, &status)
	if err == nil {
		err = detachSessionDevices(frame.Mounts)
	}

	broker.mutex.Lock()
	delete(broker.sessions, frame.ID)
	close(child.done)
	broker.mutex.Unlock()

	message := sessionwire.Frame{Kind: "cleaned", ID: frame.ID, Status: status}

	if err != nil {
		message.Error = err.Error()
	}

	broker.output.Write(message)
}

func (broker *guestBroker) launch(child *guestSession, frame sessionwire.Frame, status *int) error {
	// Linux ties Pdeathsig to the thread that created the child.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	input, writer, err := os.Pipe()
	if err != nil {
		return err
	}

	defer input.Close()
	defer writer.Close()

	reader, output, err := os.Pipe()
	if err != nil {
		return err
	}

	defer reader.Close()
	defer output.Close()

	command := exec.Command("/proc/self/exe", "--session-init")
	command.Stdin = input
	command.Stdout = output
	command.Stderr = os.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS,
		Pdeathsig:  syscall.SIGKILL,
	}

	err = command.Start()
	if err != nil {
		return err
	}

	input.Close()
	output.Close()

	// Publish the input only after its initialization frame, so close/input cannot overtake it.
	child.writer.Output = guestDeadlineWriter{file: writer}

	err = child.writer.Write(frame)
	if err != nil {
		command.Process.Kill()
	}

	broker.mutex.Lock()
	child.command = command
	child.input = writer
	closing := child.closing
	broker.mutex.Unlock()

	if closing {
		command.Process.Kill()
	}

	for err == nil {
		var event sessionwire.Frame

		event, err = sessionwire.Read(reader)
		if err != nil {
			break
		}

		event.ID = frame.ID
		if event.Kind == "finished" {
			*status = event.Status

			continue
		}

		writeErr := broker.output.Write(event)
		if writeErr != nil {
			command.Process.Kill()

			break
		}
	}

	waited := make(chan error, 1)

	go func() {
		waited <- command.Wait()
	}()

	select {
	case <-waited:
		// Exiting PID 1 kills and reaps all remaining processes in its namespace.
		return nil
	case <-time.After(15 * time.Second):
		command.Process.Kill()

		return errors.New("session namespace exit could not be confirmed")
	}
}

func (broker *guestBroker) deliver(frame sessionwire.Frame) {
	broker.mutex.Lock()
	child := broker.sessions[frame.ID]
	if child == nil {
		broker.mutex.Unlock()

		return
	}

	if frame.Kind == "close" {
		child.closing = true

		time.AfterFunc(10*time.Second, func() {
			broker.mutex.Lock()
			defer broker.mutex.Unlock()

			if child.command != nil && !channelClosedGuest(child.done) {
				child.command.Process.Kill()
			}
		})
	}

	if child.input == nil {
		broker.mutex.Unlock()

		return
	}

	input := child.input
	broker.mutex.Unlock()

	input.SetWriteDeadline(time.Now().Add(time.Second))

	err := child.writer.Write(frame)
	if err != nil {
		child.command.Process.Kill()
	}
}

func runSessionHelper(arguments []string) error {
	switch arguments[0] {
	case "--sessions":
		return startGuestService("--session-broker")
	case "--session-broker":
		return serveSessionBroker()
	case "--session-init":
		return sessionInit()
	case "--session-exec":
		return sessionExec(arguments[1:])
	case "--session-detach":
		return removeGuestPCI(arguments[1])
	default:
		return errors.New("unknown session helper mode")
	}
}

func serveSessionBroker() error {
	control, err := os.OpenFile("/dev/ttyS2", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}

	defer control.Close()

	err = configureSerial(int(control.Fd()))
	if err != nil {
		return err
	}

	ready := os.NewFile(3, "ready")
	fmt.Fprintln(ready, "ready")
	ready.Close()

	broker := guestBroker{sessions: make(map[string]*guestSession, 24), output: sessionwire.Writer{Output: guestDeadlineWriter{file: control}}}

	for {
		frame, readErr := sessionwire.Read(control)
		if readErr != nil {
			return readErr
		}

		switch frame.Kind {
		case "open":
			broker.start(frame)
		case "discard":
			go func() {
				detachErr := detachSessionDevices(frame.Mounts)
				response := sessionwire.Frame{Kind: "cleaned", ID: frame.ID}

				if detachErr != nil {
					response.Error = detachErr.Error()
				}

				broker.output.Write(response)
			}()
		default:
			broker.deliver(frame)
		}
	}
}

func channelClosedGuest(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

func sessionInit() (result error) {
	request, err := sessionwire.Read(os.Stdin)
	if err != nil {
		return err
	}

	// Exec inherits a blocking stdout descriptor. Reopen it for pollable, bounded writes.
	transport, err := os.OpenFile("/proc/self/fd/1", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}

	defer transport.Close()

	output := &sessionwire.Writer{Output: guestDeadlineWriter{file: transport}}

	defer func() {
		if result != nil {
			output.Write(sessionwire.Frame{Kind: "error", Error: result.Error()})
		}
	}()

	err = setupSessionMounts(request.Mounts)
	if err != nil {
		return err
	}

	master, slave, err := sessionPTY()
	if err != nil {
		return err
	}

	defer master.Close()
	defer slave.Close()

	command := exec.Command("/proc/self/exe", "--session-exec", request.Command)
	command.Stdin = slave
	command.Stdout = slave
	command.Stderr = slave
	command.Dir = request.Directory
	command.Env = append(os.Environ(), "TERM=xterm-256color")
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	err = command.Start()
	if err != nil {
		return err
	}

	pid := command.Process.Pid
	command.Process.Release()
	slave.Close()

	err = output.Write(sessionwire.Frame{Kind: "ready"})
	if err != nil {
		return err
	}

	readDone := make(chan struct{})

	go func() {
		defer close(readDone)
		buffer := make([]byte, 4096)

		for {
			count, readErr := master.Read(buffer)
			if count > 0 {
				writeErr := output.Write(sessionwire.Frame{Kind: "output", Data: buffer[:count]})
				if writeErr != nil {
					unix.Kill(-1, unix.SIGKILL)

					return
				}
			}

			if readErr != nil {
				return
			}
		}
	}()

	go func() {
		for {
			frame, readErr := sessionwire.Read(os.Stdin)
			if readErr != nil || frame.Kind == "close" {
				unix.Kill(-1, unix.SIGKILL)

				return
			}

			switch frame.Kind {
			case "input":
				master.SetWriteDeadline(time.Now().Add(time.Second))
				master.Write(frame.Data)
			case "resize":
				unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: frame.Rows, Col: frame.Columns})
			case "eof":
				master.Write([]byte{4})
			}
		}
	}()

	status := 1

	for {
		var waited unix.WaitStatus

		child, waitErr := unix.Wait4(-1, &waited, 0, nil)
		if errors.Is(waitErr, unix.EINTR) {
			continue
		}

		if errors.Is(waitErr, unix.ECHILD) {
			break
		}

		if waitErr != nil {
			return waitErr
		}

		if child == pid {
			status = waited.ExitStatus()

			if waited.Signaled() {
				status = 128 + int(waited.Signal())
			}

			unix.Kill(-1, unix.SIGKILL)
		}
	}

	select {
	case <-readDone:
	case <-time.After(time.Second):
	}

	// All file handles are closed before unmounting. Namespace destruction is the
	// final cleanup barrier even if a command altered its own mount topology.
	for _, v := range slices.Backward(request.Mounts) {
		err = unix.Unmount(v.Path, 0)
		if err != nil {
			return err
		}
	}

	return output.Write(sessionwire.Frame{Kind: "finished", Status: status})
}

func sessionExec(arguments []string) error {
	// Capability bounding sets are thread-local; exec must use this same thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Keep ordinary file ownership, ptrace and networking operations, but prevent
	// access to VM-wide mounts, devices, clocks, modules and power controls.
	capabilities := []int{unix.CAP_SYS_ADMIN, unix.CAP_SYS_BOOT, unix.CAP_SYS_MODULE, unix.CAP_SYS_RAWIO, unix.CAP_SYS_TIME, unix.CAP_MKNOD, unix.CAP_NET_ADMIN, unix.CAP_SYS_PTRACE, unix.CAP_SYS_RESOURCE}

	for _, capability := range capabilities {
		err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(capability), 0, 0, 0)
		if err != nil {
			return err
		}
	}

	err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
	if err != nil {
		return err
	}

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/bash"
	}

	argv := []string{shell, "-l"}

	if len(arguments) > 0 && arguments[0] != "" {
		argv = []string{shell, "-lc", arguments[0]}
	}

	return syscall.Exec(shell, argv, os.Environ())
}

func sessionPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/pts/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}

	err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0)
	if err != nil {
		master.Close()

		return nil, nil, err
	}

	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()

		return nil, nil, err
	}

	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()

		return nil, nil, err
	}

	return master, slave, nil
}

func detachSessionDevices(mounts []sessionwire.Mount) error {
	for index := range mounts {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		command := exec.CommandContext(ctx, "/proc/self/exe", "--session-detach", mounts[index].Tag)
		command.Stderr = os.Stderr

		err := command.Start()
		if err != nil {
			cancel()

			return err
		}

		done := make(chan error, 1)

		go func() {
			done <- command.Wait()
		}()

		select {
		case err = <-done:
		case <-ctx.Done():
			err = ctx.Err()
		}

		cancel()

		if err != nil {
			return fmt.Errorf("detach %s: %w", mounts[index].Tag, err)
		}
	}

	return nil
}

func removeGuestPCI(tag string) error {
	devices, err := filepath.Glob("/sys/fs/virtiofs/*/tag")
	if err != nil {
		return err
	}

	for _, device := range devices {
		data, readErr := os.ReadFile(device)
		if readErr != nil || strings.TrimSpace(string(data)) != tag {
			continue
		}

		resolved, resolveErr := filepath.EvalSymlinks(filepath.Join(filepath.Dir(device), "device"))
		if resolveErr != nil {
			return resolveErr
		}

		return os.WriteFile(filepath.Join(filepath.Dir(resolved), "remove"), []byte("1\n"), 0200)
	}

	return fmt.Errorf("virtio-fs tag %q not found for cooperative removal", tag)
}
