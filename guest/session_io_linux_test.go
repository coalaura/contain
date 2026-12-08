package main

import (
	"errors"
	"os"
	"testing"

	"github.com/coalaura/contain/internal/sessionwire"
)

func TestClosedGuestStdin(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	reader.Close()
	defer writer.Close()

	input := make(chan sessionwire.Frame, 3)
	input <- sessionwire.Frame{Kind: "input", Data: []byte("first")}
	input <- sessionwire.Frame{Kind: "input", Data: []byte("after closure")}
	input <- sessionwire.Frame{Kind: "eof"}
	close(input)

	streams := sessionIO{input: writer}

	err = streams.forwardInput(input, false)
	if err != nil {
		t.Fatalf("early stdin closure failed the session: %v", err)
	}

	if len(input) != 0 {
		t.Fatal("input after closure was not consumed")
	}
}

func TestGuestStdinFailure(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer reader.Close()
	writer.Close()

	input := make(chan sessionwire.Frame, 1)
	input <- sessionwire.Frame{Kind: "input", Data: []byte("input")}
	close(input)

	streams := sessionIO{input: writer}

	err = streams.forwardInput(input, false)
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("genuine input failure lost: %v", err)
	}
}
