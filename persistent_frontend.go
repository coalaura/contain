package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
	"github.com/coalaura/contain/internal/terminal"
	"golang.org/x/term"
)

func runPersistentFrontend(ctx context.Context, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string, start time.Time, gui bool) (result error) {
	defer func() {
		result = errors.Join(result, ctx.Err())
	}()

	signature, err := persistentSignature(mounts, snapshots)
	if err != nil {
		return err
	}

	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))

	progress := log.NewTimer(time.Millisecond)
	defer progress.Done()

	progress.Step("Connecting to image supervisor...")

	join := joinRequest{
		Signature:   signature,
		GUI:         gui,
		Ports:       config.Machine.Network.Ports,
		Mounts:      mounts,
		Command:     command,
		Interactive: interactive,
		Terminal:    terminal.DetectCapabilities(),
	}

	conn, err := connectImage(ctx, join)
	if err != nil {
		return fmt.Errorf("start image session: %w", err)
	}

	defer conn.Close()

	writer := &sessionwire.Writer{Output: deadlineWriter{conn: conn}}

	inputCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	requested := make(chan struct{})

	var (
		once        sync.Once
		intentional atomic.Bool
	)

	request := func() {
		once.Do(func() {
			close(requested)
		})
	}

	shortcut := func() {
		intentional.Store(true)
		request()
	}

	failures := make(chan error, 1)

	fail := func(failure error) {
		select {
		case failures <- failure:
		default:
		}

		request()
	}

	events := make(chan sessionwire.Frame, 64)

	go func() {
		for {
			frame, readErr := sessionwire.Read(conn)
			if readErr != nil {
				select {
				case events <- sessionwire.Frame{Kind: "error", Error: fmt.Sprintf("image supervisor disconnected: %v; VM logs: %s", readErr, paths.LogsDirectory)}:
				case <-inputCtx.Done():
				}

				return
			}

			select {
			case events <- frame:
			case <-inputCtx.Done():
				return
			}
		}
	}()

	output := make(chan []byte, 64)
	stderr := make(chan []byte, 64)
	outputDone := make(chan struct{}, 2)
	outputWorkers := 2

	go forwardPersistentOutput(inputCtx, os.Stdout, output, outputDone, fail)
	go forwardPersistentOutput(inputCtx, os.Stderr, stderr, outputDone, fail)

	var (
		resize    *terminal.Resize
		inputDone <-chan struct{}
	)

	defer func() {
		cancel()

		if output != nil {
			close(output)
			close(stderr)
		}

		if resize != nil {
			result = errors.Join(result, resize.Close())
		}

		cleanup := time.NewTimer(shutdownGrace)
		defer cleanup.Stop()

		if inputDone != nil {
			select {
			case <-inputDone:
			case <-cleanup.C:
				result = errors.Join(result, errors.New("terminal input did not stop after cancellation"))

				return
			}
		}

		for outputWorkers > 0 {
			select {
			case <-outputDone:
				outputWorkers--
			case <-cleanup.C:
				result = errors.Join(result, errors.New("terminal output did not stop after cancellation"))

				return
			}
		}

		select {
		case failure := <-failures:
			result = errors.Join(result, failure)
		default:
		}
	}()

	shutdown := requested
	contextDone := ctx.Done()

	// Pause only this frontend's reader while its terminal catches up. Keep
	// shutdown and cancellation live even when the output device stalls.
	incoming := events

	var (
		pending      chan []byte
		payload      []byte
		stalled      <-chan time.Time
		stallTimer   *time.Timer
		deadline     <-chan time.Time
		timer        *time.Timer
		outputFailed bool
	)

	defer func() {
		if stallTimer != nil {
			stallTimer.Stop()
		}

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
			progress.Done()

			err = writer.Write(sessionwire.Frame{Kind: "close"})
			if err != nil {
				return fmt.Errorf("request session cleanup: %w", err)
			}

			timer = time.NewTimer(frontendShutdownGrace)
			deadline = timer.C
		case <-deadline:
			return errors.New("session cleanup timed out; image supervisor retains any unconfirmed devices")
		case pending <- payload:
			stallTimer.Stop()
			stalled = nil
			pending = nil
			payload = nil
			incoming = events
		case <-stalled:
			stalled = nil
			pending = nil
			payload = nil
			incoming = events
			outputFailed = true
			fail(errors.New("session output stalled; output delivery incomplete"))
		case event := <-incoming:
			switch event.Kind {
			case "progress":
				if inputDone == nil && !channelClosed(requested) {
					progress.Step(string(event.Data))
				}
			case "ready":
				if inputDone != nil || channelClosed(requested) {
					continue
				}

				warnDiskPercent(nil, event.DiskPercent)
				log.Successf("Session ready in %s.\n", time.Since(start).Round(time.Millisecond))

				descriptor := terminal.Descriptor()
				if interactive && descriptor >= 0 {
					resize = terminal.WatchSize(inputCtx, descriptor, func(columns, rows int) error {
						return writer.Write(sessionwire.Frame{Kind: "resize", Columns: uint16(columns), Rows: uint16(rows)})
					})
				}

				inputDone, err = startPersistentInput(inputCtx, writer, resize, interactive, shortcut, fail)
				if err != nil {
					return err
				}
			case "output", "stderr":
				if outputFailed {
					continue
				}

				if inputDone == nil {
					progress.Done()
				}

				queue := output

				if event.Kind == "stderr" {
					queue = stderr
				}

				select {
				case queue <- event.Data:
				default:
					incoming = nil
					pending = queue
					payload = event.Data

					if stallTimer == nil {
						stallTimer = time.NewTimer(sessionWriteTimeout)
					} else {
						stallTimer.Reset(sessionWriteTimeout)
					}

					stalled = stallTimer.C
				}
			case "error":
				return errors.New(event.Error)
			case "exit":
				// Closing the queues drains output without allowing a blocked
				// terminal to retain the session indefinitely.
				close(output)
				close(stderr)
				output = nil

				drain := time.NewTimer(shutdownGrace)
				defer drain.Stop()

				var drainErr error

				for outputWorkers > 0 && drainErr == nil {
					select {
					case <-outputDone:
						outputWorkers--
					case <-drain.C:
						drainErr = errors.New("session output drain timed out; output delivery incomplete")
					}
				}

				warnDiskPercent(nil, event.DiskPercent)

				select {
				case failure := <-failures:
					drainErr = errors.Join(drainErr, failure)
				default:
				}

				if event.Error != "" {
					drainErr = errors.Join(drainErr, errors.New(event.Error))
				}

				if drainErr != nil {
					return drainErr
				}

				if event.Status != 0 && !intentional.Load() {
					return guestExitError(event.Status)
				}

				return nil
			}
		}
	}
}

func startPersistentInput(ctx context.Context, writer *sessionwire.Writer, resize *terminal.Resize, interactive bool, request func(), fail func(error)) (<-chan struct{}, error) {
	reader, pipe, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	done := make(chan struct{})
	forwardDone := make(chan struct{})

	go func() {
		defer close(forwardDone)

		forwardSessionInput(ctx, pipe, resize, interactive, request, fail)
	}()

	go func() {
		defer func() {
			reader.Close()
			<-forwardDone
			close(done)
		}()

		buffer := make([]byte, 4096)

		for {
			count, readErr := reader.Read(buffer)

			if ctx.Err() != nil {
				return
			}

			if count > 0 {
				writeErr := writer.Write(sessionwire.Frame{Kind: "input", Data: buffer[:count]})
				if writeErr != nil {
					if ctx.Err() == nil {
						fail(writeErr)
					}

					return
				}
			}

			if readErr != nil {
				if errors.Is(readErr, io.EOF) && ctx.Err() == nil {
					writeErr := writer.Write(sessionwire.Frame{Kind: "eof"})
					if writeErr != nil && ctx.Err() == nil {
						fail(fmt.Errorf("forward stdin EOF: %w", writeErr))
					}
				} else if ctx.Err() == nil {
					fail(fmt.Errorf("read session stdin: %w", readErr))
				}

				return
			}
		}
	}()

	return done, nil
}

func forwardPersistentOutput(ctx context.Context, file *os.File, queue <-chan []byte, done chan<- struct{}, fail func(error)) {
	defer func() {
		done <- struct{}{}
	}()

	for data := range queue {
		count, err := terminal.WriteFile(ctx, file, data)
		if err == nil && count != len(data) {
			err = io.ErrShortWrite
		}

		if err != nil {
			if ctx.Err() == nil {
				fail(fmt.Errorf("write session output: %w", err))
			}

			return
		}
	}
}
