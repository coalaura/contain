package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/coalaura/contain/internal/terminal"
)

func TestSessionLifetime(t *testing.T) {
	reader, writer, err := newSessionPipe()
	if err != nil {
		t.Fatal(err)
	}

	defer reader.Close()
	defer writer.Close()

	session := &supervisedSession{
		requested: make(chan struct{}),
		sizes:     make(chan [2]int, 1),
		lifetime:  reader,
	}

	startup, stopStartup := session.startupContext(t.Context())
	defer stopStartup()

	go session.readLifetime()

	var frame [4]byte

	binary.LittleEndian.PutUint16(frame[:2], 120)
	binary.LittleEndian.PutUint16(frame[2:], 40)

	_, err = writer.Write(frame[:])
	if err != nil {
		t.Fatal(err)
	}

	writer.Close()

	select {
	case <-session.requested:
	case <-time.After(time.Second):
		t.Fatal("lifetime EOF did not request shutdown")
	}

	select {
	case size := <-session.sizes:
		if size != [2]int{120, 40} {
			t.Fatalf("unexpected dimensions: %v", size)
		}
	default:
		t.Fatal("lost dimensions before disconnection")
	}

	// Repeated signals and pipe errors must converge on the same request.
	requestedAt := session.requestedAt

	session.requestShutdown()
	session.requestShutdown()

	if session.requestedAt != requestedAt {
		t.Fatal("repeated shutdown request changed the deadline")
	}

	if startup.Err() != context.Canceled {
		t.Fatal("shutdown did not cancel initialization")
	}

	lateStartup, stopLateStartup := session.startupContext(t.Context())
	defer stopLateStartup()

	if lateStartup.Err() != context.Canceled {
		t.Fatal("initialization started after shutdown")
	}
}

func TestShutdownDeadlineBeforeControlReady(t *testing.T) {
	requested := make(chan struct{})
	close(requested)

	ready := make(chan *terminal.Resize)
	exited := make(chan struct{})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	result := make(chan error, 1)

	ctx := t.Context()

	requestedAt := time.Now().Add(-hostShutdownGrace)

	go func() {
		result <- waitHostShutdown(ctx, requested, exited, ready, io.Discard, hostShutdownGrace, &requestedAt, logger)
	}()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("missing timeout before guest control initialization")
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown blocked waiting for guest control initialization")
	}
}

func TestSessionBlockedInputCancellation(t *testing.T) {
	reader, writer, err := newSessionPipe()
	if err != nil {
		t.Fatal(err)
	}

	defer reader.Close()
	defer writer.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() {
		_, writeErr := terminal.WriteFile(ctx, writer, make([]byte, 1024*1024))
		done <- writeErr
	}()

	time.Sleep(20 * time.Millisecond)

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked input write returned %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		// Unblock the writer before closing its handle on synchronous Windows pipes.
		reader.Close()

		t.Fatal("input write did not stop after cancellation")
	}
}

func TestSessionConsoleExitDoesNotRequestShutdown(t *testing.T) {
	reader, writer, err := newSessionPipe()
	if err != nil {
		t.Fatal(err)
	}

	defer reader.Close()
	defer writer.Close()

	originalInput := os.Stdin
	originalSession := session
	os.Stdin = reader

	session = &supervisedSession{requested: make(chan struct{})}

	defer func() {
		os.Stdin = originalInput
		session = originalSession
	}()

	connection, guest := net.Pipe()
	defer connection.Close()

	guest.Close()

	con := &console{conn: connection, reader: bufio.NewReader(connection)}
	done := make(chan error, 1)

	go func() {
		done <- relayTerminal(t.Context(), con, make(chan struct{}), io.Discard)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		writer.Close()
		<-done

		t.Fatal("console exit did not interrupt blocked input")
	}

	if channelClosed(session.requested) {
		t.Fatal("normal console exit requested host shutdown and could hide the guest exit status")
	}
}
