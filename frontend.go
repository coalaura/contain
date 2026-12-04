package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/coalaura/contain/internal/terminal"
	"golang.org/x/term"
)

type sessionPipe struct {
	reader *os.File
	writer *os.File
}

func (pipe sessionPipe) close() {
	pipe.reader.Close()
	pipe.writer.Close()
}

func runFrontend(ctx context.Context) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}

	// Each endpoint is close-on-exec/non-inheritable. Only the child's explicit
	// stdio and two control endpoints are duplicated into the supervisor.
	var pipes [5]sessionPipe

	for index := range pipes {
		reader, writer, pipeErr := newSessionPipe()
		if pipeErr != nil {
			return pipeErr
		}

		pipes[index] = sessionPipe{reader: reader, writer: writer}
		defer pipes[index].close()
	}

	input := pipes[0]
	output := pipes[1]
	diagnostic := pipes[2]
	lifetime := pipes[3]
	ready := pipes[4]

	cmd := exec.Command(executable)
	cmd.Stdin = input.reader
	cmd.Stdout = output.writer
	cmd.Stderr = diagnostic.writer

	err = configureSupervisor(cmd, lifetime.reader, ready.writer)
	if err != nil {
		return err
	}

	err = startSupervisor(cmd, lifetime.reader, ready.writer, input.writer)
	if err != nil {
		return fmt.Errorf("start session supervisor: %w", err)
	}

	input.reader.Close()
	output.writer.Close()
	diagnostic.writer.Close()
	lifetime.reader.Close()
	ready.writer.Close()

	requested := make(chan struct{})

	var once sync.Once

	request := func() {
		once.Do(func() {
			close(requested)
			lifetime.writer.Close()
		})
	}

	defer request()

	failures := make(chan error, 1)

	fail := func(err error) {
		select {
		case failures <- err:
		default:
		}

		request()
	}

	outputDone := make(chan struct{}, 2)

	go forwardSessionOutput(os.Stdout, output.reader, fail, outputDone)
	go forwardSessionOutput(os.Stderr, diagnostic.reader, fail, outputDone)

	exited := make(chan error, 1)

	go func() {
		exited <- cmd.Wait()
	}()

	readyDone := make(chan struct{})
	started := (<-chan struct{})(readyDone)

	go func() {
		var marker [1]byte

		_, readErr := io.ReadFull(ready.reader, marker[:])
		if readErr == nil {
			close(readyDone)
		}
	}()

	inputCtx, stopInput := context.WithCancel(context.Background())
	defer stopInput()

	var (
		state  *term.State
		resize *terminal.Resize
	)

	defer func() {
		request()

		if resize != nil {
			resize.Close()
		}

		if state != nil {
			term.Restore(int(os.Stdin.Fd()), state)
		}
	}()

	contextDone := ctx.Done()
	shutdown := requested

	var (
		deadline <-chan time.Time
		timer    *time.Timer
	)

	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-contextDone:
			contextDone = nil

			request()
		case <-shutdown:
			shutdown = nil
			started = nil

			stopInput()

			// Allow the supervisor's grace period and bounded cleanup to complete.
			timer = time.NewTimer(hostShutdownGrace + 3*shutdownGrace)
			deadline = timer.C
		case <-deadline:
			cmd.Process.Kill()

			return errors.New("session supervisor did not finish shutdown")
		case <-started:
			started = nil

			if term.IsTerminal(int(os.Stdin.Fd())) {
				state, err = term.MakeRaw(int(os.Stdin.Fd()))
				if err != nil {
					fail(err)

					continue
				}
			}

			descriptor := terminal.Descriptor()
			if descriptor >= 0 {
				resize = terminal.WatchSize(inputCtx, descriptor, func(columns, rows int) error {
					var frame [4]byte

					binary.LittleEndian.PutUint16(frame[:2], uint16(columns))
					binary.LittleEndian.PutUint16(frame[2:], uint16(rows))

					_, writeErr := lifetime.writer.Write(frame[:])
					if writeErr != nil {
						request()
					}

					return writeErr
				})

				go func() {
					<-resize.Done()

					if inputCtx.Err() == nil {
						fail(resize.Close())
					}
				}()
			}

			go forwardSessionInput(inputCtx, input.writer, resize, state != nil, request, fail)
		case waitErr := <-exited:
			stopInput()
			// A terminal writer may be blocked indefinitely. It must not hold up
			// exit status propagation or terminal restoration after the VM exits.
			drain := time.NewTimer(shutdownGrace)
			defer drain.Stop()

			for range 2 {
				select {
				case <-outputDone:
				case <-drain.C:
					return errors.Join(supervisorResult(waitErr, failures), ctx.Err())
				}
			}

			return errors.Join(supervisorResult(waitErr, failures), ctx.Err())
		}
	}
}

func forwardSessionInput(ctx context.Context, output *os.File, resize *terminal.Resize, interactive bool, request func(), fail func(error)) {
	defer output.Close()

	if !interactive {
		err := terminal.RelayInput(ctx, output, resize)
		if err != nil && ctx.Err() == nil {
			fail(err)
		}

		return
	}

	shutdown := make(chan struct{})
	input := terminal.NewInput(shutdown)

	go func() {
		select {
		case <-ctx.Done():
		case <-shutdown:
			request()
		}
	}()

	go func() {
		err := input.Forward(ctx, output)
		if err != nil && ctx.Err() == nil {
			fail(err)
		}
	}()

	err := terminal.RelayInput(ctx, input, resize)

	if ctx.Err() == nil {
		if err != nil {
			fail(err)
		}

		// EOF on an actual terminal is a hangup; redirected EOF only ends input.
		request()
	}
}

func forwardSessionOutput(output io.Writer, input io.Reader, fail func(error), done chan<- struct{}) {
	_, err := io.Copy(output, input)
	if err != nil {
		fail(err)
	}

	done <- struct{}{}
}

func supervisorResult(err error, failures <-chan error) error {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if ok {
		code := exit.ExitCode()
		if code > 0 {
			err = guestExitError(code)
		}
	}

	select {
	case failure := <-failures:
		return errors.Join(err, failure)
	default:
	}

	return err
}

func reportSessionError(err error) {
	report := func() {
		if errors.Is(err, context.Canceled) {
			log.Infoln("Session canceled.")
		} else {
			log.Errorln(err)
		}
	}

	if session != nil {
		report()

		return
	}

	// The frontend's final diagnostic must not get stuck on the same terminal
	// sink whose failure or backpressure caused the session to shut down.
	done := make(chan struct{})

	go func() {
		report()
		close(done)
	}()

	timer := time.NewTimer(shutdownGrace)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
	}
}
