package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
	"github.com/coalaura/contain/internal/terminal"
	"golang.org/x/term"
)

func runPersistentFrontend(ctx context.Context, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string) error {
	signature, err := persistentSignature(snapshots)
	if err != nil {
		return err
	}

	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))

	conn, err := connectImage(ctx, joinRequest{Signature: signature, Mounts: mounts, Command: command, Interactive: interactive})
	if err != nil {
		return fmt.Errorf("start image session: %w", err)
	}

	defer conn.Close()

	writer := &sessionwire.Writer{Output: deadlineWriter{conn: conn}}

	inputCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	requested := make(chan struct{})

	var once sync.Once

	request := func() {
		once.Do(func() {
			close(requested)
		})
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

	go forwardPersistentOutput(inputCtx, os.Stdout, output, outputDone, fail)
	go forwardPersistentOutput(inputCtx, os.Stderr, stderr, outputDone, fail)

	defer func() {
		if output != nil {
			close(output)
			close(stderr)
		}
	}()

	var (
		resize    *terminal.Resize
		inputDone <-chan struct{}
	)

	defer func() {
		cancel()

		if resize != nil {
			resize.Close()
		}

		if inputDone != nil {
			select {
			case <-inputDone:
			case <-time.After(shutdownGrace):
			}
		}
	}()

	shutdown := requested
	contextDone := ctx.Done()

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
			writer.Write(sessionwire.Frame{Kind: "close"})
			timer = time.NewTimer(45 * time.Second)
			deadline = timer.C
		case <-deadline:
			return errors.New("session cleanup timed out; image supervisor retains any unconfirmed devices")
		case event := <-events:
			switch event.Kind {
			case "ready":
				if inputDone != nil || channelClosed(requested) {
					continue
				}

				descriptor := terminal.Descriptor()
				if interactive && descriptor >= 0 {
					resize = terminal.WatchSize(inputCtx, descriptor, func(columns, rows int) error {
						return writer.Write(sessionwire.Frame{Kind: "resize", Columns: uint16(columns), Rows: uint16(rows)})
					})
				}

				inputDone, err = startPersistentInput(inputCtx, writer, resize, interactive, request, fail)
				if err != nil {
					return err
				}
			case "output", "stderr":
				queue := output

				if event.Kind == "stderr" {
					queue = stderr
				}

				select {
				case queue <- event.Data:
				default:
					fail(errors.New("session output queue exhausted"))
				}
			case "error":
				return errors.New(event.Error)
			case "exit":
				if event.Error != "" {
					return errors.New(event.Error)
				}

				// A sentinel drains already queued output without allowing a blocked
				// terminal to retain the session indefinitely.
				close(output)
				close(stderr)
				output = nil

				drain := time.NewTimer(shutdownGrace)
				defer drain.Stop()

				for range 2 {
					select {
					case <-outputDone:
					case <-drain.C:
						return errors.New("session output drain timed out")
					}
				}

				select {
				case failure := <-failures:
					return failure
				default:
				}

				if event.Status != 0 && !channelClosed(requested) {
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

	go func() {
		defer close(done)

		forwardSessionInput(ctx, pipe, resize, interactive, request, fail)
	}()

	go func() {
		defer reader.Close()

		buffer := make([]byte, 4096)

		for {
			count, readErr := reader.Read(buffer)
			if count > 0 {
				writeErr := writer.Write(sessionwire.Frame{Kind: "input", Data: buffer[:count]})
				if writeErr != nil {
					fail(writeErr)

					return
				}
			}

			if readErr != nil {
				if errors.Is(readErr, io.EOF) && ctx.Err() == nil {
					writer.Write(sessionwire.Frame{Kind: "eof"})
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
		_, err := terminal.WriteFile(ctx, file, data)
		if err != nil {
			fail(err)

			return
		}
	}
}
