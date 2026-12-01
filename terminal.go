package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/coalaura/contain/internal/terminal"

	"golang.org/x/term"
)

func relayTerminal(ctx context.Context, con *console, exited <-chan struct{}, resize *terminal.Resize, shutdown chan struct{}, output io.Writer) error {
	fd := int(os.Stdin.Fd())
	interactive := term.IsTerminal(fd)

	if interactive {
		state, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}

		defer term.Restore(fd, state)
	}

	inputCtx, stopInput := context.WithCancel(ctx)
	inputDone := make(chan error, 1)
	forwardDone := make(chan error, 1)
	inputWriter := con.Writer()

	if interactive {
		input := terminal.NewInput(shutdown)
		inputWriter = input

		go func() {
			err := input.Forward(inputCtx, con.Writer())
			forwardDone <- err

			if err != nil && inputCtx.Err() == nil {
				con.Close()
			}
		}()
	} else {
		forwardDone <- nil
	}

	go func() {
		err := terminal.RelayInput(inputCtx, inputWriter, resize)
		inputDone <- err

		if err != nil && inputCtx.Err() == nil {
			con.Close()
		}
	}()

	watchDone := make(chan struct{})
	stopWatch := make(chan struct{})

	go func() {
		defer close(watchDone)

		select {
		case <-ctx.Done():
			con.Close()
		case <-exited:
			// Drain final guest output, but do not wait forever on a worker
			// that retains the console after the main process has exited.
			con.conn.SetReadDeadline(time.Now().Add(shutdownGrace))

			select {
			case <-ctx.Done():
				con.Close()
			case <-stopWatch:
			}
		case <-stopWatch:
		}
	}()

	_, outputErr := io.Copy(output, con.Reader())

	stopInput()
	con.Close()

	close(stopWatch)
	<-watchDone

	inputErr := <-inputDone
	forwardErr := <-forwardDone

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if errors.Is(inputErr, context.Canceled) {
		inputErr = nil
	}

	if errors.Is(forwardErr, context.Canceled) {
		forwardErr = nil
	}

	if errors.Is(outputErr, os.ErrDeadlineExceeded) {
		select {
		case <-exited:
			outputErr = nil
		default:
		}
	}

	return errors.Join(relayError(inputErr), relayError(forwardErr), relayError(outputErr))
}

func startTerminalResize(ctx context.Context, con *console, address string, descriptor int) (*terminal.Resize, error) {
	control, err := ConnectConsole(ctx, address, io.Discard)
	if err != nil {
		return nil, fmt.Errorf("connect terminal resize channel: %w", err)
	}

	err = con.runShell(ctx, guestResizeCommand)
	if err != nil {
		control.Close()

		return nil, fmt.Errorf("initialize guest terminal resizing: %w", err)
	}

	return terminal.StartResize(ctx, control.conn, descriptor)
}

func relayError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed) || consoleDisconnected(err) {
		return nil
	}

	return err
}
