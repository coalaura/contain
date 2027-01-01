package desktop

import (
	"encoding/binary"
	"image"
	"time"
)

// Batch one poll cycle into one write. When the writer is busy, replace
// only consecutive motion. Button transitions, wheel ticks and keys are
// ordering barriers, including releases generated on losing focus.
type inputState struct {
	pressed map[uint32]bool
	last    image.Point
	buttons byte
	ignored byte
	motion  bool
	pending []byte
	stalled time.Time
}

func (s *inputState) key(k uint32, down bool) {
	if k == 0 {
		return
	}

	if down {
		if s.pressed == nil {
			s.pressed = make(map[uint32]bool)
		}

		s.pressed[k] = true
	} else {
		if !s.pressed[k] {
			return
		}

		delete(s.pressed, k)
	}

	s.motion = false
	s.pending = append(s.pending, keyMessage(k, down)...)
}

func (s *inputState) move(p image.Point, buttons byte) {
	motion := buttons == s.buttons && buttons&^7 == 0
	if motion && s.motion {
		s.pending = s.pending[:len(s.pending)-6]
	}

	s.pending = append(s.pending, 5, buttons)
	s.pending = binary.BigEndian.AppendUint16(s.pending, uint16(p.X))
	s.pending = binary.BigEndian.AppendUint16(s.pending, uint16(p.Y))
	s.last = p
	s.buttons = buttons
	s.motion = motion
}

func (s *inputState) handle(e event, frame size, v image.Rectangle) {
	switch e.kind {
	case focusLost, captureLost:
		if e.kind == focusLost {
			for k := range s.pressed {
				s.key(k, false)
			}
		}

		if s.buttons != 0 {
			s.move(s.last, 0)
		}

		s.ignored = 0
	case keyboard:
		s.key(e.key, e.down)
	case pointer:
		p := image.Pt(e.x, e.y)
		s.ignored &= e.buttons

		if !p.In(v) && s.buttons == 0 {
			s.ignored = e.buttons & 7

			return
		}

		if v.Empty() {
			if s.buttons != 0 && e.buttons == 0 {
				s.move(s.last, 0)
			}

			return
		}

		p = p.Sub(v.Min)
		p.X = min(frame.w-1, max(0, p.X*frame.w/v.Dx()))
		p.Y = min(frame.h-1, max(0, p.Y*frame.h/v.Dy()))

		s.move(p, e.buttons&^s.ignored)
	}
}

func (s *inputState) flush(c *client, now time.Time) bool {
	if len(s.pending) == 0 {
		return true
	}

	if c.send(s.pending) {
		s.pending = nil
		s.motion = false
		s.stalled = time.Time{}

		return true
	}

	if s.stalled.IsZero() {
		s.stalled = now
	}

	return now.Sub(s.stalled) < 5*time.Second
}

// Closing the viewer leaves the guest desktop running. Drain releases
// before exiting, but never let a stalled guest prevent window closure.
func (s *inputState) drain(c *client, stopped <-chan struct{}) {
	limit := time.After(200 * time.Millisecond)

	if len(s.pending) > 0 {
		select {
		case c.out <- s.pending:
		case <-stopped:
			return
		case <-limit:
			return
		}
	}

	select {
	case c.out <- nil:
	case <-stopped:
		return
	case <-limit:
		return
	}

	select {
	case <-stopped:
	case <-limit:
	}
}
