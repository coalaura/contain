package desktop

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

const rectangleBytes = 12 + 4

func serverReply(x, y, w, h uint16, encoding uint32) *bufio.Reader {
	data := append([]byte(protocol), 1, 1, 0, 0, 0, 0)
	data = binary.BigEndian.AppendUint16(data, width)
	data = binary.BigEndian.AppendUint16(data, height)
	data = append(data, make([]byte, 20)...)
	data = append(data, 0, 0, 0, 1)

	rectangle := []uint16{x, y, w, h}

	for _, n := range rectangle {
		data = binary.BigEndian.AppendUint16(data, n)
	}

	data = binary.BigEndian.AppendUint32(data, encoding)
	return bufio.NewReader(bytes.NewReader(append(data, 1, 2, 3, 0)))
}

func TestRawUpdate(t *testing.T) {
	c := client{out: make(chan []byte, 10), pixels: make([]byte, stride*height)}
	err := c.read(serverReply(width-1, height-1, 1, 1, 0))

	if !errors.Is(err, io.EOF) || c.dirty.n == 0 || !c.display.valid() || !bytes.Equal(c.pixels[len(c.pixels)-4:], []byte{1, 2, 3, 0}) {
		t.Fatalf("failed to decode bottom-right pixel: %v", err)
	}

	messages := [][]byte{[]byte(protocol), {1}, {1}, {0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}, {2, 0, 0, 4, 0, 0, 0, 1, 0, 0, 0, 0, 255, 255, 254, 204, 255, 255, 255, 17}, {3, 0, 0, 0, 0, 0, 5, 0, 3, 32}, {3, 1, 0, 0, 0, 0, 5, 0, 3, 32}}

	for i, want := range messages {
		select {
		case got := <-c.out:
			if !bytes.Equal(got, want) {
				t.Fatalf("message %d = %x, want %x", i, got, want)
			}
		default:
			t.Fatal("missing message", i)
		}
	}
}

func TestRejectInvalidRectangle(t *testing.T) {
	readers := []*bufio.Reader{
		serverReply(65535, 0, 2, 1, 0), serverReply(0, height, 1, 1, 0), serverReply(0, 0, 1, 1, 7),
	}

	for _, r := range readers {
		c := client{out: make(chan []byte, 10)}
		err := c.read(r)

		if err == nil || errors.Is(err, io.EOF) || c.dirty.n > 0 {
			t.Fatal("accepted invalid rectangle")
		}
	}
}

func TestFirstFrameWaitsForAllRectangles(t *testing.T) {
	// One pixel arrives, but the server disconnects before the second rectangle.
	data, err := io.ReadAll(serverReply(0, 0, 1, 1, 0))
	if err != nil {
		t.Fatal(err)
	}

	binary.BigEndian.PutUint16(data[len(data)-rectangleBytes-2:], 2)

	c := client{out: make(chan []byte, 10), pixels: make([]byte, stride*height)}
	err = c.read(bufio.NewReader(bytes.NewReader(data)))

	if !errors.Is(err, io.EOF) || c.dirty.n > 0 || c.display.valid() {
		t.Fatalf("published an incomplete initial frame: %v", err)
	}
}
