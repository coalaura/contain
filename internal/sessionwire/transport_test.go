package sessionwire

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

func TestTransportQueueIsolation(t *testing.T) {
	transport := &Transport{wake: make(chan struct{}, 1)}
	data := []byte("original")

	for range queueSize {
		err := transport.Write(Frame{Kind: "input", ID: "busy", Data: data})
		if err != nil {
			t.Fatal(err)
		}
	}

	data[0] = 'X'

	err := transport.Write(Frame{Kind: "input", ID: "busy"})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("full queue: %v", err)
	}

	err = transport.Write(Frame{Kind: "input", ID: "other"})
	if err != nil {
		t.Fatal(err)
	}

	frame := transport.take()
	if string(frame.Data) != "original" {
		t.Fatal("queued data aliases the caller's buffer")
	}

	frame = transport.take()
	if frame.ID != "other" {
		t.Fatal("busy session delayed another session")
	}

	transport.Write(Frame{Kind: "close", ID: "busy"})

	frame = transport.take()
	if frame.Kind != "close" {
		t.Fatal("close did not bypass data")
	}
}

func TestTransportAttachmentAndCleanupOrder(t *testing.T) {
	transport := &Transport{wake: make(chan struct{}, 1)}

	frames := []Frame{
		{Kind: "open", ID: "session"},
		{Kind: "input", ID: "session"},
		{Kind: "close", ID: "session"},
		{Kind: "cleaned", ID: "session"},
	}

	for _, frame := range frames {
		transport.Write(frame)
	}

	want := []string{"open", "close", "cleaned", ""}

	for _, kind := range want {
		frame := transport.take()
		if frame.Kind != kind {
			t.Fatalf("got %q, want %q", frame.Kind, kind)
		}
	}
}

func TestTransportCoalescesOutputInOrder(t *testing.T) {
	transport := &Transport{wake: make(chan struct{}, 1)}

	frames := []Frame{
		{Kind: "output", ID: "session", Data: []byte{0, 255, '\r', '\n', 27}},
		{Kind: "output", ID: "session", Data: []byte{128, 'z'}},
		{Kind: "stderr", ID: "session", Data: []byte("error")},
		{Kind: "output", ID: "session", Data: []byte("tail")},
		{Kind: "cleaned", ID: "session"},
		{Kind: "output", ID: "peer", Data: []byte("peer")},
	}

	for _, frame := range frames {
		err := transport.Write(frame)
		if err != nil {
			t.Fatal(err)
		}
	}

	want := []Frame{
		{Kind: "output", ID: "session", Data: []byte{0, 255, '\r', '\n', 27, 128, 'z'}},
		{Kind: "output", ID: "peer", Data: []byte("peer")},
		{Kind: "stderr", ID: "session", Data: []byte("error")},
		{Kind: "output", ID: "session", Data: []byte("tail")},
		{Kind: "cleaned", ID: "session"},
		{},
	}

	for _, expected := range want {
		frame := transport.take()
		if frame.Kind != expected.Kind || frame.ID != expected.ID || !bytes.Equal(frame.Data, expected.Data) {
			t.Fatalf("got %+v, want %+v", frame, expected)
		}
	}
}

func TestTransportCoalescingBoundAndWrap(t *testing.T) {
	transport := &Transport{wake: make(chan struct{}, 1)}

	for range queueSize - 1 {
		err := transport.Write(Frame{Kind: "input", ID: "session"})
		if err != nil {
			t.Fatal(err)
		}

		transport.take()
	}

	data := bytes.Repeat([]byte{0, 255}, coalesceLimit/8)

	for range 5 {
		err := transport.Write(Frame{Kind: "output", ID: "session", Data: data})
		if err != nil {
			t.Fatal(err)
		}
	}

	frame := transport.take()
	if !bytes.Equal(frame.Data, bytes.Repeat(data, 4)) {
		t.Fatal("coalescing lost bytes at the ring boundary or exceeded its limit")
	}

	frame = transport.take()
	if !bytes.Equal(frame.Data, data) {
		t.Fatal("coalescing lost the remaining output")
	}

	frame = transport.take()
	if frame.Kind != "" {
		t.Fatal("coalesced output was duplicated")
	}
}

func TestTransportAcknowledgmentAndFailure(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()

	failed := make(chan error, 1)

	transport := NewTransport(writer, func(err error) {
		failed <- err
	})

	defer transport.Close(io.ErrClosedPipe)

	transport.Write(Frame{Kind: "input", ID: "first"})
	transport.Write(Frame{Kind: "input", ID: "second"})

	frames := make(chan Frame, 2)

	go func() {
		for range 2 {
			frame, err := Read(reader)
			if err != nil {
				return
			}

			frames <- frame
		}
	}()

	select {
	case <-frames:
	case <-time.After(time.Second):
		t.Fatal("first frame stalled")
	}

	select {
	case <-frames:
		t.Fatal("second frame sent before acknowledgment")
	case <-time.After(20 * time.Millisecond):
	}

	transport.Receive(Frame{Kind: "ack"})

	select {
	case <-frames:
	case <-time.After(time.Second):
		t.Fatal("acknowledgment did not release next frame")
	}

	transport.Close(io.ErrUnexpectedEOF)

	err := transport.Write(Frame{Kind: "input", ID: "third"})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("transport reused after failure: %v", err)
	}

	select {
	case err = <-failed:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
	default:
		t.Fatal("shared failure not reported")
	}
}
