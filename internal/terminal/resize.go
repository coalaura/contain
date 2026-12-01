package terminal

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"
)

type terminalSize struct {
	columns int
	rows    int
}

type Connection interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

type Resize struct {
	control      Connection
	cancel       context.CancelFunc
	events       chan struct{}
	shutdown     chan chan error
	stopWatching func()
	done         chan struct{}
	err          error
}

func (resize *Resize) Close() error {
	resize.cancel()
	resize.control.Close()
	<-resize.done

	return resize.err
}

func (resize *Resize) Shutdown(ctx context.Context) error {
	result := make(chan error, 1)

	select {
	case resize.shutdown <- result:
	case <-resize.done:
		return errors.New("guest control channel is closed")
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (resize *Resize) notify() {
	if resize == nil {
		return
	}

	select {
	case resize.events <- struct{}{}:
	default:
	}
}

func (resize *Resize) monitor(ctx context.Context, descriptor int, size terminalSize) {
	defer close(resize.done)
	defer resize.control.Close()
	defer resize.stopWatching()

	for {
		select {
		case <-ctx.Done():
			return
		case result := <-resize.shutdown:
			var frame [4]byte

			resize.err = nil
			result <- exchangeTerminalResize(ctx, resize.control, frame[:])

			return
		case <-resize.events:
		}

		current, err := readTerminalSize(descriptor)
		if err != nil || current == size {
			continue
		}

		err = sendTerminalSize(ctx, resize.control, current)
		if err != nil {
			if ctx.Err() == nil {
				resize.err = err
			}

			continue
		}

		size = current
	}
}

func StartResize(ctx context.Context, control Connection, descriptor int) (*Resize, error) {
	// Wait until the guest has opened the UART so the initial update cannot be lost.
	err := waitTerminalResize(ctx, control)
	if err != nil {
		control.Close()

		return nil, fmt.Errorf("initialize guest terminal resizing: %w", err)
	}

	resizeCtx, cancel := context.WithCancel(ctx)

	resize := &Resize{
		control:  control,
		cancel:   cancel,
		events:   make(chan struct{}, 1),
		shutdown: make(chan chan error),
		done:     make(chan struct{}),
	}

	// Subscribe before taking the initial snapshot so a startup resize is not lost.
	resize.stopWatching = watchTerminalResize(resize)

	size, err := readTerminalSize(descriptor)
	if err == nil {
		err = sendTerminalSize(ctx, control, size)
	}

	if err != nil {
		cancel()

		resize.stopWatching()
		control.Close()

		return nil, fmt.Errorf("initialize guest terminal size: %w", err)
	}

	go resize.monitor(resizeCtx, descriptor, size)

	return resize, nil
}

func Descriptor() int {
	descriptor := int(os.Stdout.Fd())
	if term.IsTerminal(descriptor) {
		return descriptor
	}

	descriptor = int(os.Stdin.Fd())
	if term.IsTerminal(descriptor) {
		return descriptor
	}

	return -1
}

func readTerminalSize(descriptor int) (terminalSize, error) {
	columns, rows, err := term.GetSize(descriptor)
	if err != nil {
		return terminalSize{}, err
	}

	if columns <= 0 || rows <= 0 || columns > 65535 || rows > 65535 {
		return terminalSize{}, errors.New("terminal dimensions are outside 1..65535")
	}

	return terminalSize{columns: columns, rows: rows}, nil
}

func sendTerminalSize(ctx context.Context, control Connection, size terminalSize) error {
	var frame [4]byte

	binary.LittleEndian.PutUint16(frame[0:2], uint16(size.columns))
	binary.LittleEndian.PutUint16(frame[2:4], uint16(size.rows))

	return exchangeTerminalResize(ctx, control, frame[:])
}

func waitTerminalResize(ctx context.Context, control Connection) error {
	return exchangeTerminalResize(ctx, control, nil)
}

func exchangeTerminalResize(ctx context.Context, control Connection, frame []byte) error {
	deadline := time.Now().Add(5 * time.Second)
	contextDeadline, ok := ctx.Deadline()

	if ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}

	err := control.SetReadDeadline(deadline)
	if err != nil {
		return err
	}

	err = control.SetWriteDeadline(deadline)
	if err != nil {
		return err
	}

	canceled := make(chan struct{})

	stop := context.AfterFunc(ctx, func() {
		control.SetReadDeadline(time.Now())
		control.SetWriteDeadline(time.Now())

		close(canceled)
	})

	defer func() {
		if !stop() {
			<-canceled
		}

		control.SetReadDeadline(time.Time{})
		control.SetWriteDeadline(time.Time{})
	}()

	if len(frame) != 0 {
		_, err = control.Write(frame)
		if err != nil {
			return fmt.Errorf("send guest terminal size: %w", err)
		}
	}

	// The helper sends zero when ready and after each successful resize.
	var status [1]byte

	_, err = io.ReadFull(control, status[:])
	if err != nil {
		return fmt.Errorf("wait for guest terminal resize: %w", err)
	}

	if status[0] != 0 {
		return fmt.Errorf("guest terminal resize returned status %d", status[0])
	}

	return nil
}
