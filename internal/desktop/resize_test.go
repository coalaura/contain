package desktop

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"
)

func TestResizeNegotiation(t *testing.T) {
	c := client{out: make(chan []byte, 8)}
	target := size{1280, 760}
	c.resize(target, time.Now())

	if len(c.out) != 0 {
		t.Fatal("requested resize without server support")
	}

	// One screen with a nonzero ID and opaque flags.
	screens := []byte{1, 0, 0, 0, 0x12, 0x34, 0x56, 0x78, 0, 0, 0, 0, 5, 0, 3, 32, 1, 2, 3, 4}
	original := size{1280, 800}

	gotSize, err := c.readLayout(bytes.NewReader(screens), 0, 0, original)
	if err != nil || gotSize != original {
		t.Fatal(gotSize, err)
	}

	var timer resizeTimer

	now := time.Now()
	timer.update(&c, original, now)
	timer.update(&c, target, now.Add(time.Second))
	timer.update(&c, target, now.Add(time.Second+50*time.Millisecond))

	if len(c.out) != 0 {
		t.Fatal("resize sent before the window settled")
	}

	timer.update(&c, target, now.Add(2*time.Second))

	c.resize(size{1920, 1080}, now.Add(3*time.Second))

	if len(c.out) != 1 {
		t.Fatal("expected one outstanding resize")
	}

	want := []byte{251, 0, 5, 0, 2, 248, 1, 0, 0x12, 0x34, 0x56, 0x78, 0, 0, 0, 0, 5, 0, 2, 248, 1, 2, 3, 4}
	got := <-c.out

	if !bytes.Equal(got, want) {
		t.Fatalf("resize = %x, want %x", got, want)
	}

	// Refusal must retain the old desktop and suppress automatic retries.
	gotSize, err = c.readLayout(bytes.NewReader([]byte{0, 0, 0, 0}), 1, 3, size{})
	if err != nil || gotSize != original {
		t.Fatal(gotSize, err)
	}

	c.resize(target, time.Now())

	if len(c.out) != 0 {
		t.Fatal("retried a rejected mode")
	}

	c.resize(size{1379, 817}, time.Now())

	if len(c.out) != 1 {
		t.Fatal("new dimensions should allow another request")
	}
}

func TestResizeThenDecode(t *testing.T) {
	data, err := io.ReadAll(serverReply(1, 0, 1379, 817, extendedDesktopSize))
	if err != nil {
		t.Fatal(err)
	}

	// Replace the fixture's single pixel with a layout and a second update.
	data = append(data[:len(data)-4], 1, 0, 0, 0)
	screen := layout{id: 42}.message(size{1379, 817})
	data = append(data, screen[8:]...)
	data = append(data, 0, 0, 0, 1)

	rectangle := []uint16{1378, 816, 1, 1}

	for _, n := range rectangle {
		data = binary.BigEndian.AppendUint16(data, n)
	}

	pixel := []byte{17, 30, 44, 0}
	data = append(data, 0, 0, 0, 0)
	data = append(data, pixel...)

	c := client{out: make(chan []byte, 16)}
	err = c.read(bufio.NewReader(bytes.NewReader(data)))

	if !errors.Is(err, io.EOF) || c.display != (size{1379, 817}) || len(c.pixels) != 1379*817*4 || !bytes.Equal(c.pixels[len(c.pixels)-4:], pixel) {
		t.Fatal(c.display, err)
	}

	if len(c.out) < 7 {
		t.Fatalf("expected full refresh, got %d messages", len(c.out))
	}

	for range 6 {
		<-c.out
	}

	got := <-c.out
	if !bytes.Equal(got, []byte{3, 0, 0, 0, 0, 0, 5, 99, 3, 49}) {
		t.Fatalf("missing full refresh after resize: %x", got)
	}
}

func TestResizeBounds(t *testing.T) {
	sizes := []size{{0, 768}, {800, 0}, {65535, 65535}, {4097, 1}}

	for _, s := range sizes {
		c := client{}

		_, err := c.readLayout(bytes.NewReader([]byte{0, 0, 0, 0}), 0, 0, s)
		if err == nil {
			t.Fatalf("accepted dimensions %v", s)
		}
	}
}

func TestResizeTimeoutAndLateReply(t *testing.T) {
	c := client{out: make(chan []byte, 4), layout: layout{supported: true, current: size{1280, 800}}}

	now := time.Now()
	first := size{1001, 701}
	next := size{1333, 777}

	c.resize(first, now)
	c.resize(first, now.Add(6*time.Second))
	c.resize(next, now.Add(7*time.Second))

	if len(c.out) != 2 || c.layout.pending != next {
		t.Fatal("resize stuck or retried", c.layout)
	}

	sizes := []size{first, next}

	for _, s := range sizes {
		body := append([]byte{1, 0, 0, 0}, c.layout.message(s)[8:]...)

		got, err := c.readLayout(bytes.NewReader(body), 1, 0, s)
		if err != nil || got != s {
			t.Fatal(got, err)
		}

		if s == first && c.layout.pending != next {
			t.Fatal("late ack cleared new resize")
		}
	}

	if c.layout.pending.valid() {
		t.Fatal("new resize not acknowledged")
	}
}
