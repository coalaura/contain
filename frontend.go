package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coalaura/contain/internal/terminal"
	"golang.org/x/term"
)

type sessionPipe struct {
	reader *os.File
	writer *os.File
}

type sessionInputWriter struct {
	ctx  context.Context
	file *os.File
}

func (writer sessionInputWriter) Write(data []byte) (int, error) {
	return terminal.WriteFile(writer.ctx, writer.file, data)
}

func (pipe sessionPipe) close() {
	pipe.reader.Close()
	pipe.writer.Close()
}

func runFrontend(ctx context.Context) (result error) {
	executable, err := os.Executable()
	if err != nil {
		return err
	}

	// Each endpoint is close-on-exec/non-inheritable. Only the child's explicit
	// stdio and two control endpoints are duplicated into the supervisor.
	var pipes [5]sessionPipe

	defer func() {
		closed := make(chan struct{})

		go func() {
			defer close(closed)

			for _, pipe := range pipes {
				if pipe.reader != nil {
					pipe.close()
				}
			}
		}()

		select {
		case <-closed:
		case <-time.After(shutdownGrace):
			result = errors.Join(result, errors.New("session pipes did not close after cancellation"))
		}
	}()

	for index := range pipes {
		reader, writer, pipeErr := newSessionPipe()
		if pipeErr != nil {
			return pipeErr
		}

		pipes[index] = sessionPipe{reader: reader, writer: writer}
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

	capabilities := terminal.DetectCapabilities()
	cmd.Args = slices.Insert(cmd.Args, 5, capabilities.Term, capabilities.ColorTerm)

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
	inputCtx, stopInput := context.WithCancel(context.Background())
	defer stopInput()

	var (
		once        sync.Once
		intentional atomic.Bool
	)

	request := func() {
		once.Do(func() {
			close(requested)
			stopInput()
			go lifetime.writer.Close()
		})
	}

	defer request()

	shortcut := func() {
		intentional.Store(true)
		request()
	}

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

	var (
		inputDone chan struct{}
		resize    *terminal.Resize
	)

	defer func() {
		request()

		stopped := make(chan error, 1)

		go func() {
			if inputDone != nil {
				<-inputDone
			}

			var err error

			if resize != nil {
				err = resize.Close()
			}

			stopped <- err
		}()

		select {
		case err := <-stopped:
			result = errors.Join(result, err)
		case <-time.After(shutdownGrace):
			result = errors.Join(result, errors.New("terminal input did not stop after cancellation"))
		}

		result = errors.Join(result, supervisorResult(nil, failures))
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
			timer = time.NewTimer(supervisorShutdownGrace)
			deadline = timer.C
		case <-deadline:
			killErr := cmd.Process.Kill()

			return errors.Join(errors.New("session supervisor did not finish shutdown"), killErr)
		case <-started:
			started = nil

			if channelClosed(requested) || ctx.Err() != nil {
				request()

				continue
			}

			descriptor := terminal.Descriptor()
			if descriptor >= 0 {
				resize = terminal.WatchSize(inputCtx, descriptor, func(columns, rows int) error {
					var frame [4]byte

					binary.LittleEndian.PutUint16(frame[:2], uint16(columns))
					binary.LittleEndian.PutUint16(frame[2:], uint16(rows))

					_, writeErr := terminal.WriteFile(inputCtx, lifetime.writer, frame[:])

					return writeErr
				})

				go func() {
					<-resize.Done()

					if inputCtx.Err() == nil {
						fail(resize.Close())
					}
				}()
			}

			inputDone = make(chan struct{})
			interactive := term.IsTerminal(int(os.Stdin.Fd()))

			go func() {
				defer close(inputDone)

				forwardSessionInput(inputCtx, input.writer, resize, interactive, shortcut, fail)
			}()
		case waitErr := <-exited:
			stopInput()

			if intentional.Load() && cmd.ProcessState.ExitCode() == interruptedStatus {
				waitErr = nil
			}

			// A terminal writer may be blocked indefinitely. It must not hold up
			// exit status propagation or terminal restoration after the VM exits.
			drain := time.NewTimer(shutdownGrace)
			defer drain.Stop()

			for range 2 {
				select {
				case <-outputDone:
				case <-drain.C:
					return errors.Join(supervisorResult(waitErr, failures), ctx.Err(), errors.New("session output drain timed out; output delivery incomplete"))
				}
			}

			return errors.Join(supervisorResult(waitErr, failures), ctx.Err())
		}
	}
}

func forwardSessionInput(ctx context.Context, output *os.File, resize *terminal.Resize, interactive bool, request func(), fail func(error)) {
	defer output.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	writer := sessionInputWriter{ctx: ctx, file: output}

	if !interactive {
		err := terminal.RelayInput(ctx, writer, resize, false)
		if err != nil && !errors.Is(err, context.Canceled) {
			fail(err)
		}

		return
	}

	shutdown := make(chan struct{})
	input := terminal.NewInput(shutdown)
	forwardDone := make(chan struct{})

	go func() {
		select {
		case <-ctx.Done():
		case <-shutdown:
			request()
		}
	}()

	go func() {
		defer close(forwardDone)

		err := input.Forward(ctx, writer)
		if err != nil && ctx.Err() == nil {
			fail(err)
		}
	}()

	err := terminal.RelayInput(ctx, input, resize, true)
	if err != nil && !errors.Is(err, context.Canceled) {
		fail(err)
	}

	if ctx.Err() == nil {
		// EOF on an actual terminal is a hangup; redirected EOF only ends input.
		fail(errors.New("terminal input disconnected"))
	}

	cancel()
	<-forwardDone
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
		if errors.Is(err, context.Canceled) && !errors.Is(err, errFuseShutdown) {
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
