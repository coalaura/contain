package terminal

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

const (
	inputCapacity   = 1024 * 1024
	shortcutTimeout = 50 * time.Millisecond
)

type Input struct {
	mutex            sync.Mutex
	buffer           [inputCapacity]byte
	start            int
	count            int
	ready            chan struct{}
	shutdown         chan struct{}
	requested        bool
	sequence         [32]byte
	length           int
	sequenceDeadline time.Time
}

func (input *Input) Write(data []byte) (int, error) {
	return input.write(data, true)
}

// WriteKey preserves a native key event without interpreting it as part of a VT shortcut.
func (input *Input) WriteKey(data []byte) (int, error) {
	return input.write(data, false)
}

func (input *Input) RequestShutdown() {
	input.mutex.Lock()
	defer input.mutex.Unlock()

	input.requestShutdown()
}

func (input *Input) write(data []byte, detectShortcut bool) (int, error) {
	input.mutex.Lock()
	defer input.mutex.Unlock()

	if input.requested {
		return len(data), nil
	}

	if detectShortcut {
		now := time.Now()
		if !now.Before(input.sequenceDeadline) {
			input.length = 0
		}

		for _, character := range data {
			if input.shutdownKey(character, now) {
				input.requestShutdown()

				return len(data), nil
			}
		}
	} else {
		input.length = 0
	}

	if len(data) > len(input.buffer)-input.count {
		// Request poweroff before the input error closes the console, so the host
		// shutdown controller owns the grace period instead of the disconnect timer.
		input.requestShutdown()

		return 0, errors.New("guest is not consuming terminal input: input queue is full; requesting guest shutdown")
	}

	end := (input.start + input.count) % len(input.buffer)
	count := copy(input.buffer[end:], data)
	copy(input.buffer[:], data[count:])
	input.count += len(data)

	select {
	case input.ready <- struct{}{}:
	default:
	}

	return len(data), nil
}

func (input *Input) Forward(ctx context.Context, output io.Writer) error {
	var buffer [4096]byte

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		input.mutex.Lock()

		count := min(input.count, len(buffer), len(input.buffer)-input.start)
		copy(buffer[:], input.buffer[input.start:input.start+count])
		input.start = (input.start + count) % len(input.buffer)
		input.count -= count

		input.mutex.Unlock()

		if count == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-input.ready:
				continue
			}
		}

		written, err := output.Write(buffer[:count])
		if err != nil {
			return err
		}

		if written != count {
			return io.ErrShortWrite
		}
	}
}

func (input *Input) shutdownKey(character byte, now time.Time) bool {
	if input.length == 1 && character == 0x18 {
		input.length = 0

		return true
	}

	if character == 0x1b {
		input.sequence[0] = character
		input.length = 1

		// ESC is forwarded immediately. Only briefly associate it with following
		// bytes, otherwise a later, separate Ctrl+X would request poweroff.
		input.sequenceDeadline = now.Add(shortcutTimeout)

		return false
	}

	if input.length == 0 {
		return false
	}

	if input.length == len(input.sequence) || (input.length == 1 && character != '[') {
		input.length = 0

		return false
	}

	input.sequence[input.length] = character
	input.length++

	if input.length <= 2 || character < 0x40 || character > 0x7e {
		return false
	}

	sequence := string(input.sequence[:input.length])
	input.length = 0

	// Enhanced keyboard protocols can encode Ctrl+Alt+X instead of ESC followed by Ctrl+X.
	// These bytes may already have reached the guest; shutdown discards pending input.
	return sequence == "\x1b[120;7u" || sequence == "\x1b[120;7:1u" || sequence == "\x1b[120;7:2u" || sequence == "\x1b[27;7;120~"
}

func (input *Input) requestShutdown() {
	if input.requested {
		return
	}

	input.requested = true
	input.count = 0
	input.length = 0

	close(input.shutdown)
}

func NewInput(shutdown chan struct{}) *Input {
	// Keep reading host keys even when writes to the guest console are blocked.
	// A bounded queue prevents an unresponsive guest from retaining unlimited paste data.
	return &Input{
		ready:    make(chan struct{}, 1),
		shutdown: shutdown,
	}
}
