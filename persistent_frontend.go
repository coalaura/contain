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

	conn, err := connectImage(ctx, joinRequest{Signature: signature, Mounts: mounts, Command: command})
	if err != nil {
		return err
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

	fail := func(error) {
		request()
	}

	events := make(chan sessionwire.Frame, 64)

	go func() {
		for {
			frame, readErr := sessionwire.Read(conn)
			if readErr != nil {
				select {
				case events <- sessionwire.Frame{Kind: "error", Error: fmt.Sprintf("image supervisor disconnected: %v", readErr)}:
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
	outputDone := make(chan struct{})

	go func(queue <-chan []byte) {
		defer close(outputDone)

		for data := range queue {
			_, writeErr := terminal.WriteFile(inputCtx, os.Stdout, data)
			if writeErr != nil {
				request()

				return
			}
		}
	}(output)

	defer func() {
		if output != nil {
			close(output)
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
				if descriptor >= 0 {
					resize = terminal.WatchSize(inputCtx, descriptor, func(columns, rows int) error {
						return writer.Write(sessionwire.Frame{Kind: "resize", Columns: uint16(columns), Rows: uint16(rows)})
					})
				}

				inputDone, err = startPersistentInput(inputCtx, writer, resize, request, fail)
				if err != nil {
					return err
				}
			case "output":
				select {
				case output <- event.Data:
				default:
					request()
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
				output = nil

				select {
				case <-outputDone:
				case <-time.After(shutdownGrace):
				}

				if event.Status != 0 && !channelClosed(requested) {
					return guestExitError(event.Status)
				}

				return nil
			}
		}
	}
}

func startPersistentInput(ctx context.Context, writer *sessionwire.Writer, resize *terminal.Resize, request func(), fail func(error)) (<-chan struct{}, error) {
	reader, pipe, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		forwardSessionInput(ctx, pipe, resize, term.IsTerminal(int(os.Stdin.Fd())), request, fail)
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
