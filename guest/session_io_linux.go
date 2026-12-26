package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

type guestDeadlineWriter struct {
	file *os.File
}

type sessionIO struct {
	input       *os.File
	stdout      *os.File
	stderr      *os.File
	childInput  *os.File
	childOutput *os.File
	childError  *os.File
}

func (writer guestDeadlineWriter) Write(data []byte) (int, error) {
	err := writer.file.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err != nil {
		return 0, err
	}

	return writer.file.Write(data)
}

func (streams *sessionIO) closeChild() {
	streams.childInput.Close()
	streams.childOutput.Close()
	streams.childError.Close()
}

func (streams *sessionIO) close() {
	streams.closeChild()
	streams.input.Close()
	streams.stdout.Close()
	streams.stderr.Close()
}

func (streams *sessionIO) receive(pid int, interactive bool, stopped chan<- error) {
	input := make(chan sessionwire.Frame, 64)

	stop := func(err error) {
		select {
		case stopped <- err:
		default:
		}

		unix.Kill(-1, unix.SIGKILL)
	}

	go func() {
		err := streams.forwardInput(input, interactive)
		if err != nil {
			stop(err)
		}
	}()

	defer close(input)

	for {
		frame, err := sessionwire.Read(os.Stdin)
		if err != nil {
			stop(fmt.Errorf("read session input: %w", err))

			return
		}

		if frame.Kind == "close" {
			// The command owns a separate session. Keep its mount and network
			// relays alive while the shell and foreground job handle SIGTERM.
			if interactive {
				foreground, err := unix.IoctlGetInt(int(streams.input.Fd()), unix.TIOCGPGRP)
				if err == nil && foreground > 1 && foreground != pid {
					unix.Kill(-foreground, unix.SIGTERM)
				}
			}

			unix.Kill(-pid, unix.SIGTERM)

			return
		}

		switch frame.Kind {
		case "resize":
			if interactive {
				unix.IoctlSetWinsize(int(streams.input.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: frame.Rows, Col: frame.Columns})
			}
		case "input", "eof":
			select {
			case input <- frame:
			default:
				stop(errors.New("guest stdin queue exhausted"))

				return
			}
		}
	}
}

func (streams *sessionIO) forwardInput(input <-chan sessionwire.Frame, interactive bool) error {
	closed := false

	for frame := range input {
		if closed {
			continue
		}

		if frame.Kind == "eof" {
			streams.input.Close()
			closed = true

			continue
		}

		streams.input.SetWriteDeadline(time.Now().Add(time.Second))

		_, err := streams.input.Write(frame.Data)
		if err != nil {
			if !interactive && errors.Is(err, unix.EPIPE) {
				streams.input.Close()
				closed = true

				continue
			}

			return fmt.Errorf("write guest stdin: %w", err)
		}
	}

	return nil
}

func openSessionIO(command *exec.Cmd, interactive bool) (*sessionIO, error) {
	streams := &sessionIO{}

	var err error

	if interactive {
		streams.input, streams.childInput, err = sessionPTY()
		streams.stdout = streams.input
		streams.childOutput = streams.childInput
		streams.childError = streams.childInput

		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	} else {
		streams.childInput, streams.input, err = os.Pipe()
		if err == nil {
			streams.stdout, streams.childOutput, err = os.Pipe()
		}

		if err == nil {
			streams.stderr, streams.childError, err = os.Pipe()
		}

		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}

	if err != nil {
		streams.close()

		return nil, err
	}

	command.Stdin = streams.childInput
	command.Stdout = streams.childOutput
	command.Stderr = streams.childError

	return streams, nil
}

func forwardGuestOutput(reader *os.File, kind string, interactive bool, output *sessionwire.Writer, done chan<- error) {
	var result error

	defer func() {
		done <- result
	}()

	buffer := make([]byte, 4096)

	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			writeErr := output.Write(sessionwire.Frame{Kind: kind, Data: buffer[:count]})
			if writeErr != nil {
				result = fmt.Errorf("forward guest %s: %w", kind, writeErr)
				unix.Kill(-1, unix.SIGKILL)

				return
			}
		}

		if err != nil {
			// Linux PTY masters report EIO when the last slave closes.
			if !errors.Is(err, io.EOF) && (!interactive || !errors.Is(err, unix.EIO)) {
				result = fmt.Errorf("read guest %s: %w", kind, err)
				unix.Kill(-1, unix.SIGKILL)
			}

			return
		}
	}
}
