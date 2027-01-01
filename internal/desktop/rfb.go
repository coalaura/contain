// Package desktop displays the private TigerVNC session.
// The viewer runs in a separate process and exits when either pipe closes.
package desktop

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"runtime"
	"sync"
	"time"
)

const (
	width    = 1280
	height   = 800
	stride   = width * 4
	protocol = "RFB 003.008\n"
)

type client struct {
	out     chan []byte
	mutex   sync.Mutex
	pixels  []byte
	display size
	layout  layout
	dirty   bool
}

func Run(input io.Reader, output io.Writer) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	window, err := openWindow()
	if err != nil {
		return err
	}

	defer window.close()

	_, err = output.Write([]byte{1})
	if err != nil {
		return err
	}

	c := &client{out: make(chan []byte, 256)}
	done := make(chan error, 2)

	go func() {
		for msg := range c.out {
			_, err := output.Write(msg)
			if err != nil {
				done <- err

				return
			}
		}
	}()

	go func() {
		done <- c.read(bufio.NewReader(input))
	}()

	ticker := time.NewTicker(time.Second / 60)
	defer ticker.Stop()

	var (
		pixels []byte
		frame  size
		resize resizeTimer
	)

	pressed := make(map[uint32]bool)

	for {
		select {
		case err := <-done:
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		case <-ticker.C:
		}

		c.mutex.Lock()

		paint := c.dirty
		if paint {
			if frame != c.display {
				frame = c.display
				pixels = make([]byte, len(c.pixels))
			}

			copy(pixels, c.pixels)

			c.dirty = false
		}

		c.mutex.Unlock()

		for range 256 {
			event, ok := window.poll()
			if !ok {
				break
			}

			if len(pixels) == 0 && event.kind != quit {
				continue
			}

			switch event.kind {
			case quit:
				return nil
			case expose:
				paint = true
			case focusLost:
				for key := range pressed {
					if !c.send(keyMessage(key, false)) {
						return errors.New("desktop input stalled")
					}
				}

				clear(pressed)

				if !c.send([]byte{5, 0, 0, 0, 0, 0}) {
					return errors.New("desktop input stalled")
				}
			case keyboard:
				if event.down {
					pressed[event.key] = true
				} else {
					delete(pressed, event.key)
				}

				if !c.send(keyMessage(event.key, event.down)) {
					return errors.New("desktop input stalled")
				}
			case pointer:
				data := []byte{5, event.buttons}
				data = binary.BigEndian.AppendUint16(data, uint16(min(frame.w-1, max(0, event.x))))
				data = binary.BigEndian.AppendUint16(data, uint16(min(frame.h-1, max(0, event.y))))

				if !c.send(data) {
					return errors.New("desktop input stalled")
				}
			}
		}

		if frame.valid() {
			resize.update(c, window.area(), time.Now())
		}

		if paint && len(pixels) > 0 {
			window.draw(pixels, frame)
		}
	}
}

type eventKind int

const (
	quit eventKind = iota + 1
	expose
	keyboard
	pointer
	focusLost
)

type event struct {
	kind    eventKind
	key     uint32
	down    bool
	buttons byte
	x, y    int
}

func keyMessage(key uint32, down bool) []byte {
	msg := []byte{4, 0, 0, 0}

	if down {
		msg[1] = 1
	}

	return binary.BigEndian.AppendUint32(msg, key)
}

func (c *client) send(data []byte) bool {
	select {
	case c.out <- data:
		return true
	default:
		return false
	}
}

func (c *client) read(r *bufio.Reader) error {
	header := make([]byte, 24)

	read := func(n int) error {
		_, err := io.ReadFull(r, header[:n])
		return err
	}

	discard := func(size uint32) error {
		if size > 1<<20 {
			return errors.New("oversized RFB string")
		}

		_, err := io.CopyN(io.Discard, r, int64(size))
		return err
	}

	err := read(len(protocol))
	if err != nil {
		return err
	}

	if string(header[:len(protocol)]) != protocol {
		return errors.New("expected RFB 3.8")
	}

	c.out <- []byte(protocol)

	count, err := r.ReadByte()
	if err != nil {
		return err
	}

	available := false

	for range count {
		method, err := r.ReadByte()
		if err != nil {
			return err
		}

		available = available || method == 1
	}

	if !available {
		return errors.New("unsupported RFB security type")
	}

	c.out <- []byte{1}

	err = read(4)
	if err != nil {
		return err
	}

	if binary.BigEndian.Uint32(header) != 0 {
		return errors.New("RFB handshake failed")
	}

	c.out <- []byte{1}

	err = read(24)
	if err != nil {
		return err
	}

	dimensions := size{int(binary.BigEndian.Uint16(header)), int(binary.BigEndian.Uint16(header[2:]))}
	if !dimensions.valid() {
		return errors.New("unexpected desktop size")
	}

	err = discard(binary.BigEndian.Uint32(header[20:]))
	if err != nil {
		return err
	}

	c.mutex.Lock()
	c.layout.current = dimensions
	c.mutex.Unlock()

	// Little-endian BGRX, raw rectangles and ExtendedDesktopSize.
	// TigerVNC renders the cursor into the framebuffer.
	c.out <- []byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	c.out <- binary.BigEndian.AppendUint32([]byte{2, 0, 0, 2, 0, 0, 0, 0}, extendedDesktopSize)
	c.out <- dimensions.request(false)

	// Decode privately. Never expose a partial update to the paint thread.
	back := make([]byte, dimensions.w*dimensions.h*4)

	for {
		kind, err := r.ReadByte()
		if err != nil {
			return err
		}

		switch kind {
		case 0:
			err = read(3)
			if err != nil {
				return err
			}

			var (
				dirty   image.Rectangle
				resized = false
			)

			count := binary.BigEndian.Uint16(header[1:])

			for range count {
				err = read(12)
				if err != nil {
					return err
				}

				x := int(binary.BigEndian.Uint16(header))
				y := int(binary.BigEndian.Uint16(header[2:]))
				w := int(binary.BigEndian.Uint16(header[4:]))
				h := int(binary.BigEndian.Uint16(header[6:]))

				switch binary.BigEndian.Uint32(header[8:]) {
				case extendedDesktopSize:
					next, err := c.readLayout(r, x, y, size{w, h})
					if err != nil {
						return err
					}

					if next != dimensions {
						dimensions = next
						back = nil
						resized = true
						dirty = image.Rectangle{}
					}

					continue
				case 0:
				default:
					return errors.New("unsupported RFB encoding")
				}

				if x+w > dimensions.w || y+h > dimensions.h || w == 0 || h == 0 {
					return errors.New("invalid RFB rectangle")
				}

				if len(back) != dimensions.w*dimensions.h*4 {
					back = make([]byte, dimensions.w*dimensions.h*4)
				}

				for row := y; row < y+h; row++ {
					start := (row*dimensions.w + x) * 4

					_, err = io.ReadFull(r, back[start:start+w*4])
					if err != nil {
						return err
					}
				}

				dirty = dirty.Union(image.Rect(x, y, x+w, y+h))
			}

			if !dirty.Empty() {
				c.mutex.Lock()

				if c.display != dimensions {
					c.display = dimensions
					c.pixels = make([]byte, len(back))
				}

				for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
					start := (y*dimensions.w + dirty.Min.X) * 4
					end := start + dirty.Dx()*4
					copy(c.pixels[start:end], back[start:end])
				}

				c.dirty = true
				c.mutex.Unlock()
			}

			c.out <- dimensions.request(!resized)
		case 2: // Bell
		case 3: // Ignore server clipboard data.
			err = read(7)
			if err != nil {
				return err
			}

			err = discard(binary.BigEndian.Uint32(header[3:]))
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported RFB message %d", kind)
		}
	}
}
