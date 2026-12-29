package sessionwire

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

type bootstrapFixture struct {
	io.Reader
	io.Writer
	deadlineError error
}

type shortWriter struct{}

func (socket bootstrapFixture) SetDeadline(time.Time) error {
	return socket.deadlineError
}

func (shortWriter) Write(data []byte) (int, error) {
	return len(data) - 1, nil
}

func TestNetworkHandshake(t *testing.T) {
	address := netip.MustParseAddr("fdab:1234:5678::2")

	var wire bytes.Buffer

	err := SendNetworkHandshake(&wire, address)
	if err != nil {
		t.Fatal(err)
	}

	reply := wire.Bytes()

	received, err := ReadNetworkHandshake(&wire)
	if err != nil || received != address {
		t.Fatalf("gateway address %s: %v", received, err)
	}

	_, err = ReadNetworkHandshake(bytes.NewReader(reply[:len(reply)-1]))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated handshake: %v", err)
	}

	reply[len(NetworkHandshake)] = 0x20

	_, err = ReadNetworkHandshake(bytes.NewReader(reply))
	if err == nil {
		t.Fatal("accepted a non-ULA guest address")
	}
}

func TestBootstrapRoundTrip(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()

	payload := bytes.Repeat([]byte("abcd"), bootstrapChunk+1)
	done := make(chan error, 1)

	go func() {
		done <- SendBootstrap(host, func(output io.Writer) error {
			_, err := output.Write(payload)
			return err
		})

		host.Close()
	}()

	var received bytes.Buffer

	err := ReceiveBootstrap(guest, &received)
	if err != nil {
		t.Fatal(err)
	}

	err = <-done
	if err != nil || !bytes.Equal(received.Bytes(), payload) {
		t.Fatalf("received %d of %d bytes: %v", received.Len(), len(payload), err)
	}
}

func TestBootstrapRejectsIncompleteTransfers(t *testing.T) {
	transfers := []string{"\x01\x00", "\x02\x00\x00\x00a", "\x01\x00\x00\x00a", "\x01\x00\x02\x00"}

	for _, transfer := range transfers {
		var reply bytes.Buffer

		socket := bootstrapFixture{Reader: strings.NewReader(transfer), Writer: &reply}

		err := ReceiveBootstrap(socket, io.Discard)
		if err == nil || reply.Len() != 0 {
			t.Fatalf("invalid transfer %q: error %v, reply %x", transfer, err, reply.Bytes())
		}
	}

	socket := bootstrapFixture{Reader: strings.NewReader("\x01\x00\x00\x00a\x00\x00\x00\x00"), Writer: io.Discard}

	err := ReceiveBootstrap(socket, shortWriter{})
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short destination write: %v", err)
	}
}

func TestBootstrapSenderFailures(t *testing.T) {
	socket := bootstrapFixture{Reader: strings.NewReader("\x01"), Writer: io.Discard}

	stream := func(output io.Writer) error {
		_, err := io.WriteString(output, "hello")
		return err
	}

	err := SendBootstrap(socket, stream)
	if err == nil {
		t.Fatal("accepted invalid acknowledgment")
	}

	socket.Writer = shortWriter{}

	err = SendBootstrap(socket, stream)
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short socket write: %v", err)
	}

	socket.deadlineError = io.ErrClosedPipe

	err = SendBootstrap(socket, stream)
	if !errors.Is(err, socket.deadlineError) {
		t.Fatalf("deadline failure: %v", err)
	}
}

func TestRejectMalformedFrames(t *testing.T) {
	frames := []string{"\x00\x00\x00\x00", "\x00\x10\x00\x01", "\x00\x00\x00\x02{}", "\x00\x00\x00\x04{"}

	for _, frame := range frames {
		_, err := Read(strings.NewReader(frame))
		if err == nil {
			t.Fatalf("accepted malformed frame %q", frame)
		}
	}
}

func TestTransportRejectsOversizeWithoutClosingPeers(t *testing.T) {
	host, peer := net.Pipe()
	defer host.Close()
	defer peer.Close()

	err := peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}

	transport := NewTransport(host, func(error) {
		host.Close()
	})

	defer transport.Close(nil)

	err = transport.Receive(Frame{Kind: "ack"})
	if err == nil {
		t.Fatal("accepted unsolicited acknowledgment")
	}

	err = transport.Write(Frame{Kind: "open", ID: "first", Command: strings.Repeat("x", MaxFrame)})
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized open: %v", err)
	}

	err = transport.Write(Frame{Kind: "open", ID: "second", Command: "true"})
	if err != nil {
		t.Fatal(err)
	}

	frame, err := Read(peer)
	if err != nil || frame.ID != "second" || frame.Command != "true" {
		t.Fatalf("peer received %+v: %v", frame, err)
	}

	err = transport.Receive(Frame{Kind: "ack"})
	if err != nil {
		t.Fatal(err)
	}

	err = transport.Receive(Frame{Kind: "ack"})
	if err == nil {
		t.Fatal("accepted duplicate acknowledgment")
	}

	transport.Close(nil)
}

func TestAttachmentPrecedesCancellation(t *testing.T) {
	kinds := []string{"open", "discard"}

	for _, kind := range kinds {
		transport := Transport{wake: make(chan struct{}, 1)}
		order := []string{kind, "input", "resize", "close"}

		for _, action := range order {
			err := transport.Write(Frame{Kind: action, ID: "session"})
			if err != nil {
				t.Fatal(err)
			}
		}

		first := transport.take()
		second := transport.take()
		last := transport.take()

		if first.Kind != kind || second.Kind != "close" || last.Kind != "" {
			t.Fatalf("unexpected order: %q, %q, %q", first.Kind, second.Kind, last.Kind)
		}
	}
}
