package main

import (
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

func (streams *sessionIO) receive(interactive bool) {
	input := make(chan sessionwire.Frame, 64)

	go func() {
		for frame := range input {
			if frame.Kind == "eof" {
				streams.input.Close()

				return
			}

			streams.input.SetWriteDeadline(time.Now().Add(time.Second))

			_, err := streams.input.Write(frame.Data)
			if err != nil {
				unix.Kill(-1, unix.SIGKILL)

				return
			}
		}
	}()

	defer close(input)

	for {
		frame, err := sessionwire.Read(os.Stdin)
		if err != nil || frame.Kind == "close" {
			unix.Kill(-1, unix.SIGKILL)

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
				unix.Kill(-1, unix.SIGKILL)

				return
			}
		}
	}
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

func forwardGuestOutput(reader *os.File, kind string, output *sessionwire.Writer, done chan<- struct{}) {
	defer func() {
		done <- struct{}{}
	}()

	buffer := make([]byte, 4096)

	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			writeErr := output.Write(sessionwire.Frame{Kind: kind, Data: buffer[:count]})
			if writeErr != nil {
				unix.Kill(-1, unix.SIGKILL)

				return
			}
		}

		if err != nil {
			return
		}
	}
}
