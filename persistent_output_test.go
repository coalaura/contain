package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
)

func TestSessionFinalDrain(t *testing.T) {
	client, consumer := net.Pipe()
	defer client.Close()
	defer consumer.Close()

	consumer.SetDeadline(time.Now().Add(5 * time.Second))

	frames := make(chan sessionwire.Frame, 2)
	frames <- sessionwire.Frame{Kind: "output", Data: []byte{0, 255, 13, 10}}
	frames <- sessionwire.Frame{Kind: "stderr", Data: []byte{128, 0, 27}}

	connection := imageSession{conn: client, events: frames, stop: make(chan struct{})}
	connection.close()

	completed := make(chan error, 1)

	go func() {
		completed <- connection.drain(io.Discard, time.Now().Add(time.Second))
	}()

	stdout, err := sessionwire.Read(consumer)
	if err != nil {
		t.Fatal(err)
	}

	stderr, err := sessionwire.Read(consumer)
	if err != nil {
		t.Fatal(err)
	}

	if stdout.Kind != "output" || !bytes.Equal(stdout.Data, []byte{0, 255, 13, 10}) || stderr.Kind != "stderr" || !bytes.Equal(stderr.Data, []byte{128, 0, 27}) {
		t.Fatalf("final output corrupted: %v, %v", stdout, stderr)
	}

	err = <-completed
	if err != nil {
		t.Fatal(err)
	}
}

func TestSessionIncompleteDrain(t *testing.T) {
	cases := []string{"expired", "blocked", "disconnected"}

	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			client, consumer := net.Pipe()
			defer client.Close()
			defer consumer.Close()

			frames := make(chan sessionwire.Frame, 1)
			frames <- sessionwire.Frame{Kind: "output", Data: []byte("must be delivered")}
			connection := imageSession{conn: client, events: frames}
			deadline := time.Now().Add(25 * time.Millisecond)

			switch name {
			case "expired":
				deadline = time.Now().Add(-time.Second)
			case "disconnected":
				consumer.Close()
			}

			err := connection.drain(io.Discard, deadline)
			if err == nil {
				t.Fatal("incomplete output reported success")
			}
		})
	}
}

func TestPersistentOutputFailure(t *testing.T) {
	cases := []string{"failed write", "cleanup cancellation"}

	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "output")
			if err != nil {
				t.Fatal(err)
			}

			file.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			if name == "cleanup cancellation" {
				cancel()
			}

			queue := make(chan []byte, 1)
			queue <- []byte("output")
			close(queue)

			var failure error

			forwardPersistentOutput(ctx, file, queue, make(chan struct{}, 1), func(err error) {
				failure = err
			})

			if name == "failed write" && failure == nil {
				t.Fatal("output failure was discarded")
			}

			if name == "cleanup cancellation" && failure != nil {
				t.Fatalf("cleanup cancellation obscured the original failure: %v", failure)
			}
		})
	}
}

func TestTerminalANSITransport(t *testing.T) {
	// Catppuccin Mocha text/base RGB colors, an indexed color, OSC and non-text bytes.
	data := []byte("\x1b[38;2;205;214;244m\x1b[48;2;30;30;46mCatppuccin\x1b[0m\x1b[38;5;141m256\x1b[0m\x1b]0;title\x07\x00\xff\r\n")
	modes := []string{"persistent", "temporary"}

	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "output")
			if err != nil {
				t.Fatal(err)
			}

			defer file.Close()

			fail := func(err error) {
				t.Errorf("forward output: %v", err)
			}

			done := make(chan struct{}, 1)

			if mode == "persistent" {
				var transport bytes.Buffer

				writer := sessionwire.Writer{Output: &transport}

				err = writer.Write(sessionwire.Frame{Kind: "output", Data: data})
				if err != nil {
					t.Fatal(err)
				}

				frame, readErr := sessionwire.Read(&transport)
				if readErr != nil {
					t.Fatal(readErr)
				}

				queue := make(chan []byte, 1)
				queue <- frame.Data
				close(queue)

				forwardPersistentOutput(context.Background(), file, queue, done, fail)
			} else {
				forwardSessionOutput(file, bytes.NewReader(data), fail, done)
			}

			<-done

			_, err = file.Seek(0, io.SeekStart)
			if err != nil {
				t.Fatal(err)
			}

			output, err := io.ReadAll(file)
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(output, data) {
				t.Fatalf("ANSI bytes changed: got %q, want %q", output, data)
			}
		})
	}
}
