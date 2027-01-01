package desktop

import (
	"errors"
	"image"
	"io"
	"time"
)

// Keep small, disjoint updates (e.g. the caret and the clock) separate.
// A fragmented update costs at most one full repaint after the limit.
type damage struct {
	rects [32]image.Rectangle
	n     int
}

func (d *damage) add(r image.Rectangle) {
	if r.Empty() {
		return
	}

	for i := 0; i < d.n; i++ {
		a := d.rects[i]
		sameColumns := a.Min.X == r.Min.X && a.Max.X == r.Max.X
		sameRows := a.Min.Y == r.Min.Y && a.Max.Y == r.Max.Y

		if a.In(r) || r.In(a) || (sameColumns || sameRows) && a.Inset(-1).Overlaps(r) {
			d.rects[i] = a.Union(r)

			return
		}
	}

	if d.n == len(d.rects) {
		for _, a := range d.rects {
			r = r.Union(a)
		}

		d.n = 0
	}

	d.rects[d.n] = r
	d.n++
}

func (s size) bounds() image.Rectangle {
	return image.Rect(0, 0, s.w, s.h)
}

func copyRect(dst, src []byte, frame size, r image.Rectangle) {
	if r.Dx() == frame.w {
		start := 4 * frame.w * r.Min.Y
		end := 4 * frame.w * r.Max.Y

		copy(dst[start:end], src[start:end])

		return
	}

	for y := r.Min.Y; y < r.Max.Y; y++ {
		start := 4 * (y*frame.w + r.Min.X)
		end := start + 4*r.Dx()

		copy(dst[start:end], src[start:end])
	}
}

// The paint thread owns its snapshot. Never hold the decoder lock over
// a native call. While minimized, accumulate damage without copying pixels.
type surface struct {
	frame     size
	pixels    []byte
	published time.Time
}

func (c *client) snapshot(s *surface, visible bool) (damage, *cursorShape) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if !visible {
		return damage{}, nil
	}

	s.published = time.Time{}

	if c.dirty.n > 0 {
		s.published = c.stats.latest
	}

	d := c.dirty
	cursor := c.cursor

	if s.frame != c.display {
		s.frame = c.display
		s.pixels = make([]byte, len(c.pixels))

		d.n = 0
		d.add(s.frame.bounds())
	}

	for _, r := range d.rects[:d.n] {
		copyRect(s.pixels, c.pixels, s.frame, r)
	}

	c.dirty.n = 0
	c.cursor = nil

	return d, cursor
}

// Use the same physical pixel boundaries for presentation and hit testing.
func viewport(frame, area size) image.Rectangle {
	if !frame.valid() || area.w <= 0 || area.h <= 0 {
		return image.Rectangle{}
	}

	w := area.w
	h := area.h

	if w*frame.h > h*frame.w {
		w = max(1, (h*frame.w+frame.h/2)/frame.h)
	} else {
		h = max(1, (w*frame.h+frame.w/2)/frame.w)
	}

	x := (area.w - w) / 2
	y := (area.h - h) / 2

	return image.Rect(x, y, x+w, y+h)
}

const richCursor uint32 = 0xffffff11 // RFB Cursor (-239)

type cursorShape struct {
	size
	hot    image.Point
	pixels []byte // premultiplied BGRA
}

func readCursor(r io.Reader, x, y, w, h int) (*cursorShape, error) {
	if w == 0 || h == 0 {
		return &cursorShape{}, nil
	}

	if w > 256 || h > 256 || x >= w || y >= h {
		return nil, errors.New("invalid RFB cursor")
	}

	pixels := make([]byte, 4*w*h)

	_, err := io.ReadFull(r, pixels)
	if err != nil {
		return nil, err
	}

	stride := (w + 7) / 8

	mask := make([]byte, stride*h)

	_, err = io.ReadFull(r, mask)
	if err != nil {
		return nil, err
	}

	for i := range w * h {
		p := pixels[4*i : 4*i+4]

		if mask[(i/w)*stride+(i%w)/8]&(0x80>>((i%w)%8)) != 0 {
			p[3] = 255
		} else {
			clear(p)
		}
	}

	return &cursorShape{size{w, h}, image.Pt(x, y), pixels}, nil
}

// A CopyRect can overlap its source in either direction. Go's copy handles
// horizontal overlap. For vertical overlap, traverse away from the source.
func moveRect(pixels []byte, frame size, dst image.Rectangle, src image.Point) {
	first := 0
	step := 1

	if dst.Min.Y > src.Y {
		first = dst.Dy() - 1
		step = -1
	}

	width := 4 * dst.Dx()

	row := first

	for i := 0; i < dst.Dy(); i++ {
		from := 4 * ((src.Y+row)*frame.w + src.X)
		to := 4 * ((dst.Min.Y+row)*frame.w + dst.Min.X)

		copy(pixels[to:to+width], pixels[from:from+width])

		row += step
	}
}
