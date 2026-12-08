package sessionwire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

type shortWriter struct {
	calls int
}

func (writer *shortWriter) Write(data []byte) (int, error) {
	writer.calls++

	return len(data) - 1, nil
}

func TestWriterStopsAfterPartialFrame(t *testing.T) {
	output := new(shortWriter)
	writer := Writer{Output: output}
	frame := Frame{Kind: "close"}

	for range 2 {
		err := writer.Write(frame)
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("expected short write, got %v", err)
		}
	}

	if output.calls != 1 {
		t.Fatal("writer reused a corrupted stream")
	}
}

func TestReadRejectsInvalidLengths(t *testing.T) {
	lengths := []uint32{0, MaxFrame + 1}

	for _, length := range lengths {
		var header [4]byte

		binary.BigEndian.PutUint32(header[:], length)

		_, err := Read(bytes.NewReader(header[:]))
		if err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("length %d was not rejected before reading its body: %v", length, err)
		}
	}
}
