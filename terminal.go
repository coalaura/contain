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
)

func relayTerminal(ctx context.Context, con *console, exited <-chan struct{}, output io.Writer) error {
	inputCtx, stopInput := context.WithCancel(ctx)
	defer stopInput()

	inputDone := make(chan struct{})

	go func() {
		defer close(inputDone)

		err := terminal.RelayInput(inputCtx, con.Writer(), nil, true)
		if err != nil && inputCtx.Err() == nil {
			session.requestShutdown()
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

	select {
	case <-inputDone:
	case <-time.After(shutdownGrace):
		return errors.Join(relayError(outputErr), errors.New("guest input did not stop after cancellation"))
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if errors.Is(outputErr, os.ErrDeadlineExceeded) {
		select {
		case <-exited:
			outputErr = nil
		default:
		}
	}

	return relayError(outputErr)
}

func startTerminalResize(ctx context.Context, con *console, address string, descriptor int) (*terminal.Resize, error) {
	control, err := ConnectConsole(ctx, address, io.Discard)
	if err != nil {
		return nil, fmt.Errorf("connect terminal resize channel: %w", err)
	}

	err = con.runShell(ctx, guestAgentCommand+` /dev/ttyS1 "$(tty)"`)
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
