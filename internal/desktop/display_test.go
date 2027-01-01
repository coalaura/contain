package desktop

import (
	"bufio"
	"bytes"
	"errors"
	"image"
	"io"
	"testing"
)

func TestCursorMaskAndHotspot(t *testing.T) {
	data := bytes.Repeat([]byte{1, 2, 3, 0}, 18)
	data = append(data, 0x80, 0x80, 0x40, 0)

	shape, err := readCursor(bytes.NewReader(data), 8, 1, 9, 2)
	if err != nil || shape.hot != image.Pt(8, 1) {
		t.Fatal(shape, err)
	}

	for i := range 18 {
		want := []byte{0, 0, 0, 0}

		if i == 0 || i == 8 || i == 10 {
			want = []byte{1, 2, 3, 255}
		}

		if !bytes.Equal(shape.pixels[4*i:4*i+4], want) {
			t.Fatal("bad cursor pixel", i)
		}
	}

	_, err = readCursor(bytes.NewReader(data[:73]), 0, 0, 9, 2)
	if err == nil {
		t.Fatal("short mask")
	}

	_, err = readCursor(bytes.NewReader(data), 9, 0, 9, 2)
	if err == nil {
		t.Fatal("bad hotspot")
	}

	hidden, err := readCursor(bytes.NewReader(nil), 0, 0, 0, 0)
	if err != nil || len(hidden.pixels) != 0 {
		t.Fatal("cannot hide cursor")
	}
}

func TestCursorOnlyUpdate(t *testing.T) {
	c := client{out: make(chan []byte, 10)}
	data, _ := io.ReadAll(serverReply(0, 0, 0, 0, richCursor))

	err := c.read(bufio.NewReader(bytes.NewReader(data[:len(data)-4])))
	if !errors.Is(err, io.EOF) || c.cursor == nil || c.dirty.n != 0 || c.display.valid() {
		t.Fatal("cursor published an empty first frame", err)
	}
}

func TestSnapshotDamage(t *testing.T) {
	c := client{display: size{9, 7}, pixels: bytes.Repeat([]byte{1}, 9*7*4)}

	var s surface

	d, _ := c.snapshot(&s, true)
	if d.n != 1 || d.rects[0] != c.display.bounds() {
		t.Fatal("missing initial repaint")
	}

	clear(c.pixels)

	c.dirty.add(image.Rect(0, 0, 2, 1))
	c.dirty.add(image.Rect(8, 5, 9, 7))

	d, _ = c.snapshot(&s, false)
	if d.n != 0 || c.dirty.n != 2 {
		t.Fatal("damage consumed while minimized")
	}

	d, _ = c.snapshot(&s, true)
	if d.n != 2 || c.dirty.n != 0 {
		t.Fatal("lost damage")
	}

	for i, v := range s.pixels {
		x := i / 4 % 9
		y := i / 4 / 9

		if (v == 0) != (y == 0 && x < 2 || x == 8 && y >= 5) {
			t.Fatal("unexpected pixel copy", x, y)
		}
	}
}
