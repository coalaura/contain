package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coalaura/contain/internal/terminal"
)

func TestTemporaryCommandShutdown(t *testing.T) {
	host, guest := net.Pipe()
	defer guest.Close()
	defer host.Close()

	err := guest.SetDeadline(time.Now().Add(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}

	go guest.Write([]byte{0})

	control, err := terminal.StartResize(t.Context(), host, -1)
	if err != nil {
		t.Fatal(err)
	}

	defer control.Close()

	supervisor := &supervisedSession{
		ctx:           t.Context(),
		processExited: make(chan struct{}),
		commandExited: make(chan struct{}),
		requested:     make(chan struct{}),
		controlReady:  make(chan *terminal.Resize, 1),
		stderr:        &sessionOutput{queue: make(chan outputChunk, 2)},
	}

	supervisor.controlReady <- control
	result := make(chan error, 1)

	go func() {
		result <- supervisor.waitHostShutdown(5*time.Second, slog.New(slog.DiscardHandler))
	}()

	var output bytes.Buffer

	status := newGuestStatusWriter(&output, "\x1eEXIT:", supervisor.commandExited)
	payload := strings.Repeat("x", 4096)

	_, err = io.WriteString(status, payload+"\x1eEXIT:37")
	if err != nil {
		t.Fatal(err)
	}

	if channelClosed(supervisor.commandExited) {
		t.Fatal("partial status triggered poweroff")
	}

	_, err = status.Write([]byte{0x1f})
	if err != nil {
		t.Fatal(err)
	}

	var frame [4]byte

	_, err = io.ReadFull(guest, frame[:])
	if err != nil || frame != [4]byte{} {
		t.Fatalf("poweroff frame %v: %v", frame, err)
	}

	_, err = guest.Write([]byte{0})
	if err != nil {
		t.Fatal(err)
	}

	close(supervisor.processExited)

	err = <-result
	if err != nil {
		t.Fatal(err)
	}

	if channelClosed(supervisor.requested) || len(supervisor.stderr.queue) != 0 {
		t.Fatal("command exit treated as an external interruption")
	}

	err = guestSessionResult(status.status)
	if !errors.Is(err, guestExitError(37)) || output.String() != payload {
		t.Fatalf("unexpected result %v with %d output bytes", err, output.Len())
	}
}

func TestTemporaryFuseDisconnect(t *testing.T) {
	commandExited := make(chan struct{})
	disconnected := make(chan string, 1)
	disconnected <- "/workspace/test"

	err := waitGuestShutdown(t.Context(), nil, disconnected, commandExited, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "/workspace/test") {
		t.Fatalf("lost relay failure: %v", err)
	}

	close(commandExited)
	disconnected <- "/workspace/test"

	err = waitGuestShutdown(t.Context(), nil, disconnected, commandExited, nil, nil, nil)
	if err != nil {
		t.Fatalf("disconnect during poweroff: %v", err)
	}
}

func TestCommandShutdownWaitsForCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		commandExited := make(chan struct{})
		processExited := make(chan struct{})
		cleaned := make(chan struct{})
		result := make(chan error, 1)

		close(commandExited)

		go func() {
			result <- waitConsoleShutdown(t.Context(), processExited, cleaned, nil, commandExited, shutdownGrace)
		}()

		// Poweroff can take longer than the console disconnect grace period.
		time.Sleep(2 * shutdownGrace)
		close(processExited)
		synctest.Wait()

		select {
		case err := <-result:
			t.Fatalf("returned before VM cleanup: %v", err)
		default:
		}

		close(cleaned)

		err := <-result
		if err != nil {
			t.Fatal(err)
		}
	})
}
