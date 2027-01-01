package desktop

import (
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// Bound allocations independently of what the peer advertises.
const (
	maxDimension               = 4096
	extendedDesktopSize uint32 = 0xfffffecc // RFB -308
)

type size struct {
	w, h int
}

func (s size) valid() bool {
	return s.w > 0 && s.h > 0 && s.w <= maxDimension && s.h <= maxDimension
}

func (s size) request(incremental bool) []byte {
	data := []byte{3, 0, 0, 0, 0, 0}

	if incremental {
		data[1] = 1
	}

	data = binary.BigEndian.AppendUint16(data, uint16(s.w))
	return binary.BigEndian.AppendUint16(data, uint16(s.h))
}

// TigerVNC advertises the screen ID in the first ExtendedDesktopSize
// rectangle. Preserve it and the flags for the lifetime of that screen.
type layout struct {
	current, pending, rejected size
	supported                  bool
	sent                       time.Time
	id, flags                  uint32
}

func (l layout) message(s size) []byte {
	data := make([]byte, 24)
	data[0] = 251 // SetDesktopSize, one screen at (0,0)
	data[6] = 1
	binary.BigEndian.PutUint16(data[2:], uint16(s.w))
	binary.BigEndian.PutUint16(data[4:], uint16(s.h))
	binary.BigEndian.PutUint32(data[8:], l.id)
	copy(data[16:20], data[2:6])
	binary.BigEndian.PutUint32(data[20:], l.flags)

	return data
}

func (c *client) resize(target size, now time.Time) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	l := &c.layout

	// RFB has no request IDs. Suppress the timed-out mode until the
	// user selects a different one. Keep fitting the last good frame.
	if l.pending.valid() && now.Sub(l.sent) >= 5*time.Second {
		l.rejected = l.pending
		l.pending = size{}
	}

	if !target.valid() || !l.supported || l.pending.valid() || l.current == target || l.rejected == target {
		return
	}

	if c.send(l.message(target)) {
		l.pending = target
		l.sent = now
	}
}

type resizeTimer struct {
	target  size
	changed time.Time
}

// Coalesce resize events. Minimized windows have no usable client area.
func (t *resizeTimer) update(c *client, area size, now time.Time) {
	if area.w <= 0 || area.h <= 0 {
		return
	}

	target := size{min(area.w, maxDimension), min(area.h, maxDimension)}
	if target != t.target {
		t.target = target
		t.changed = now
	} else if now.Sub(t.changed) >= 120*time.Millisecond {
		c.resize(target, now)
	}
}

func (c *client) readLayout(r io.Reader, reason, status int, s size) (size, error) {
	var head [4]byte

	_, err := io.ReadFull(r, head[:])
	if err != nil {
		return size{}, err
	}

	var screen [16]byte

	for range head[0] {
		_, err = io.ReadFull(r, screen[:])
		if err != nil {
			return size{}, err
		}
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()

	l := &c.layout

	// A late success still changes the framebuffer, but cannot acknowledge
	// a newer request for a different size. Refusals have no valid size.
	if reason == 1 && (status != 0 || s == l.pending) {
		requested := l.pending
		l.pending = size{}

		// On refusal even the dimensions are undefined. Keep displaying
		// the last valid desktop without retrying on every paint.
		if status != 0 {
			if requested.valid() {
				l.rejected = requested
			}

			return l.current, nil
		}
	}

	if !s.valid() {
		return size{}, errors.New("invalid RFB desktop size")
	}

	if l.current != s {
		l.rejected = size{}
	}

	l.current = s
	l.supported = head[0] == 1
	l.id = binary.BigEndian.Uint32(screen[:])
	l.flags = binary.BigEndian.Uint32(screen[12:])

	return s, nil
}

// The event loop sleeps indefinitely unless a resize, retry or timeout is due.
func (t *resizeTimer) deadline(c *client) time.Time {
	c.mutex.Lock()
	l := c.layout
	c.mutex.Unlock()

	if !t.target.valid() || !l.supported {
		return time.Time{}
	}

	if l.pending.valid() {
		return l.sent.Add(5 * time.Second)
	}

	if t.target != l.current && t.target != l.rejected {
		return t.changed.Add(120 * time.Millisecond)
	}

	return time.Time{}
}
