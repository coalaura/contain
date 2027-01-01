package desktop

import (
	"bytes"
	"image"
	"testing"
	"time"
)

func TestReleaseOnFocusLoss(t *testing.T) {
	var s inputState

	frame := size{1280, 800}

	send := func(e event) {
		s.handle(e, frame, frame.bounds())
	}

	send(event{kind: focusLost})

	if len(s.pending) != 0 {
		t.Fatal("idle focus loss moved pointer")
	}

	send(event{kind: keyboard, key: 0xffe3, down: true})
	send(event{kind: pointer, buttons: 1, x: 881, y: 504})
	send(event{kind: captureLost})
	send(event{kind: focusLost})
	send(event{kind: focusLost})

	want := append(keyMessage(0xffe3, true), 5, 1, 3, 113, 1, 248, 5, 0, 3, 113, 1, 248)
	want = append(want, keyMessage(0xffe3, false)...)

	if !bytes.Equal(s.pending, want) {
		t.Fatalf("input = %x, want %x", s.pending, want)
	}
}

func TestMotionBackpressure(t *testing.T) {
	c := client{out: make(chan []byte, 1)}
	c.out <- []byte{1}

	var s inputState

	now := time.Now()

	for i := range 300 {
		s.move(image.Pt(i, 1), 0)

		if !s.flush(&c, now.Add(time.Duration(i)*time.Millisecond)) {
			t.Fatal("temporary stall")
		}
	}

	s.move(image.Pt(299, 1), 1)

	for i := range 300 {
		s.move(image.Pt(i, 2), 1)
	}

	s.key('x', true)
	s.move(image.Pt(300, 2), 1)
	s.key('x', false)
	s.move(image.Pt(300, 2), 0)
	s.move(image.Pt(300, 2), 8)
	s.move(image.Pt(300, 2), 0)
	<-c.out

	if !s.flush(&c, now.Add(time.Second)) {
		t.Fatal("failed to drain")
	}

	want := []byte{5, 0, 1, 43, 0, 1, 5, 1, 1, 43, 0, 1, 5, 1, 1, 43, 0, 2}
	want = append(want, keyMessage('x', true)...)
	want = append(want, 5, 1, 1, 44, 0, 2)
	want = append(want, keyMessage('x', false)...)
	want = append(want, 5, 0, 1, 44, 0, 2, 5, 8, 1, 44, 0, 2, 5, 0, 1, 44, 0, 2)

	got := <-c.out
	if !bytes.Equal(got, want) {
		t.Fatalf("input = %x, want %x", got, want)
	}
}

func TestViewportAndCapture(t *testing.T) {
	frame := size{1280, 800}

	v := viewport(frame, size{1000, 500})
	if v != image.Rect(100, 0, 900, 500) {
		t.Fatal(v)
	}

	var s inputState

	move := func(x, y int, b byte) {
		s.handle(event{kind: pointer, buttons: b, x: x, y: y}, frame, v)
	}

	move(25, 10, 1)
	move(500, 250, 1)

	if s.buttons != 0 {
		t.Fatal("bar click leaked into guest")
	}

	move(500, 250, 0)

	if s.last != image.Pt(640, 400) {
		t.Fatal(s.last)
	}

	move(500, 250, 1)
	move(999, 500, 0)

	if s.buttons != 0 || s.last != image.Pt(1279, 799) {
		t.Fatal("release outside image", s.last)
	}
}
