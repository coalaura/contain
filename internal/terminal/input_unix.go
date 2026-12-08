//go:build !windows

package terminal

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func RelayInput(ctx context.Context, output io.Writer, resize *Resize, raw bool) (result error) {
	descriptor := int(os.Stdin.Fd())
	interactive := term.IsTerminal(descriptor)

	if interactive {
		// stdin and stdout can share an open file description. Reopen the tty
		// so nonblocking reads do not also make terminal output nonblocking.
		input, err := unix.Open("/proc/self/fd/"+strconv.Itoa(descriptor), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}

		defer unix.Close(input)

		descriptor = input
	}

	flags, err := unix.FcntlInt(uintptr(descriptor), unix.F_GETFL, 0)
	if err != nil {
		return err
	}

	err = unix.SetNonblock(descriptor, true)
	if err != nil {
		return err
	}

	defer func() {
		_, restoreErr := unix.FcntlInt(uintptr(descriptor), unix.F_SETFL, flags)
		result = errors.Join(result, restoreErr)
	}()

	if interactive && raw {
		state, err := term.MakeRaw(descriptor)
		if err != nil {
			return err
		}

		defer func() {
			if ctx.Err() != nil {
				result = nil
			}

			result = errors.Join(result, term.Restore(descriptor, state))
		}()
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}

	defer reader.Close()
	defer writer.Close()

	canceled := make(chan struct{})

	stop := context.AfterFunc(ctx, func() {
		writer.Write([]byte{1})

		close(canceled)
	})

	defer func() {
		if !stop() {
			<-canceled
		}
	}()

	var buffer [4096]byte

	// A cancellation pipe wakes the blocking wait without periodic timeouts.
	poll := []unix.PollFd{
		{Fd: int32(descriptor), Events: unix.POLLIN},
		{Fd: int32(reader.Fd()), Events: unix.POLLIN},
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		_, err := unix.Poll(poll, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return err
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Read nonblocking after poll: another attached terminal reader can
		// consume the readiness notification before this goroutine runs.
		count, err := unix.Read(descriptor, buffer[:])
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			continue
		}

		if count > 0 {
			_, writeErr := output.Write(buffer[:count])
			if writeErr != nil {
				return writeErr
			}
		}

		if err != nil {
			return err
		}

		if count == 0 {
			return nil
		}
	}
}

func WriteFile(ctx context.Context, file *os.File, data []byte) (int, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	err := file.SetWriteDeadline(time.Time{})
	if errors.Is(err, os.ErrNoDeadline) {
		// Terminals and regular files need not support deadlines. Callers forward
		// output on bounded, independent workers and bound their final drain.
		return file.Write(data)
	}

	if err != nil {
		return 0, err
	}

	done := make(chan struct{})

	stop := context.AfterFunc(ctx, func() {
		file.SetWriteDeadline(time.Now())
		close(done)
	})

	defer func() {
		if !stop() {
			<-done
		}

		file.SetWriteDeadline(time.Time{})
	}()

	count, err := file.Write(data)

	if ctx.Err() != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		return count, ctx.Err()
	}

	return count, err
}
