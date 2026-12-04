package main

import (
	"encoding/binary"
	"io"
	"log/slog"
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
	session.requestShutdown()
	session.requestShutdown()
}

func TestShutdownDeadlineBeforeControlReady(t *testing.T) {
	requested := make(chan struct{})
	close(requested)

	ready := make(chan *terminal.Resize)
	exited := make(chan struct{})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	result := make(chan error, 1)

	ctx := t.Context()

	go func() {
		result <- waitHostShutdown(ctx, requested, exited, ready, io.Discard, 10*time.Millisecond, logger)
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
