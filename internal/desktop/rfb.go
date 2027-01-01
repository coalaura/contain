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
	"os"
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
	out          chan []byte
	mutex        sync.Mutex
	pixels       []byte
	display      size
	layout       layout
	dirty        damage
	cursor       *cursorShape
	serverCursor bool
	wake         func()
	measure      bool
	stats        frameStats
}

func Run(input io.Reader, output io.Writer, ready func() error) error {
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

	c := &client{
		out:          make(chan []byte, 32),
		serverCursor: !window.localCursor(),
		wake:         window.wake,
		measure:      os.Getenv("CONTAIN_GUI_STATS") == "1",
	}

	stats := viewerStats{start: time.Now()}

	done := make(chan error, 2)
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		defer window.wake()

		for msg := range c.out {
			if msg == nil {
				return
			}

			_, err := output.Write(msg)
			if err != nil {
				done <- err

				return
			}
		}
	}()

	go func() {
		done <- c.read(bufio.NewReaderSize(input, 64<<10))
		window.wake()
	}()

	var (
		delay    time.Duration = -1
		repaint  bool
		screen   surface
		resize   resizeTimer
		state    inputState
		shown    bool
		fallback bool
	)

	for {
		err := window.wait(delay)
		if err != nil {
			return err
		}

		delay = -1

		select {
		case err := <-done:
			if errors.Is(err, io.EOF) {
				if !shown {
					return errors.New("desktop disconnected before the first frame")
				}

				return nil
			}

			return err
		default:
		}

		area := window.area()
		view := viewport(screen.frame, area)

		processed := 0

		for ; processed < 512 && len(state.pending) < 64<<10; processed++ {
			e, ok := window.poll()
			if !ok {
				break
			}

			switch e.kind {
			case quit:
				state.handle(event{kind: focusLost}, screen.frame, view)
				state.drain(c, stopped)

				return nil
			case expose:
				repaint = true

				area = window.area()
				view = viewport(screen.frame, area)
			default:
				if screen.frame.valid() {
					state.handle(e, screen.frame, view)
				}
			}
		}

		exhausted := processed == 512 || len(state.pending) >= 64<<10

		now := time.Now()
		if !state.flush(c, now) {
			return errors.New("desktop input stalled for 5 seconds")
		}

		// Service input even when DXGI has a frame queued. Until the swap
		// chain is ready, keep merging damage in the decoder's snapshot.
		visible := area.w > 0 && area.h > 0
		if visible && screen.frame.valid() {
			resize.update(c, area, now)

			due := resize.deadline(c)
			if !due.IsZero() {
				delay = max(time.Millisecond, due.Sub(now))
			}
		}

		if len(state.pending) > 0 {
			delay = time.Millisecond
		} else if exhausted {
			delay = 0
		}

		if !visible || !window.drawable() {
			continue
		}

		first := !screen.frame.valid()

		dirty, cursor := c.snapshot(&screen, true)
		if cursor != nil && !fallback {
			err := window.setCursor(cursor)
			if err != nil {
				// A native driver can reject a particular shape. Let TigerVNC
				// composite it instead, and ignore in-flight local cursor updates.
				if window.setCursor(&cursorShape{}) != nil || !c.send(encodings(false)) {
					return fmt.Errorf("set desktop cursor: %w", err)
				}

				fallback = true
			}
		}

		if !screen.frame.valid() {
			continue
		}

		if first {
			// Arm resize negotiation even if this is the only frame.
			delay = 0
		}

		dest := viewport(screen.frame, area)

		if repaint {
			repaint = false
			dirty.n = 0
			dirty.add(screen.frame.bounds())
		}

		if dirty.n == 0 {
			continue
		}

		start := time.Now()

		err = window.draw(screen, dest, dirty)
		if err != nil {
			return err
		}

		if c.measure {
			title := stats.presented(c, window.backend(), start, screen.published)
			if title != "" {
				window.title(title)
			}
		}

		if !shown {
			err := ready()
			if err != nil {
				return err
			}

			shown = true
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
	captureLost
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

func encodings(localCursor bool) []byte {
	data := binary.BigEndian.AppendUint32([]byte{2, 0, 0, 3, 0, 0, 0, 1, 0, 0, 0, 0}, extendedDesktopSize)

	if localCursor {
		data[3]++
		data = binary.BigEndian.AppendUint32(data, richCursor)
	}

	return data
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

	// Little-endian BGRX, CopyRect, raw rectangles and ExtendedDesktopSize.
	// Without Cursor support the server composites the pointer.
	c.out <- []byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	c.out <- encodings(!c.serverCursor)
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
				dirty   damage
				cursor  *cursorShape
				resized = false
			)

			var (
				started time.Time
				raw     int64
				copied  int64
				copies  int64
			)

			if c.measure {
				started = time.Now()
			}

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

				encoding := binary.BigEndian.Uint32(header[8:])

				switch encoding {
				case richCursor:
					cursor, err = readCursor(r, x, y, w, h)
					if err != nil {
						return err
					}

					continue
				case extendedDesktopSize:
					next, err := c.readLayout(r, x, y, size{w, h})
					if err != nil {
						return err
					}

					if next != dimensions {
						dimensions = next
						back = nil
						resized = true
						dirty.n = 0
					}

					continue
				case 0, 1:
				default:
					return errors.New("unsupported RFB encoding")
				}

				if x+w > dimensions.w || y+h > dimensions.h || w == 0 || h == 0 {
					return errors.New("invalid RFB rectangle")
				}

				if len(back) != dimensions.w*dimensions.h*4 {
					back = make([]byte, dimensions.w*dimensions.h*4)
				}

				if encoding == 1 {
					err = read(4)
					if err != nil {
						return err
					}

					sx := int(binary.BigEndian.Uint16(header))
					sy := int(binary.BigEndian.Uint16(header[2:]))

					if sx+w > dimensions.w || sy+h > dimensions.h {
						return errors.New("invalid RFB CopyRect source")
					}

					dst := image.Rect(x, y, x+w, y+h)
					moveRect(back, dimensions, dst, image.Pt(sx, sy))
					dirty.add(dst)

					copied += int64(4 * w * h)
					copies++

					continue
				}

				raw += int64(4 * w * h)

				for row := y; row < y+h; row++ {
					start := (row*dimensions.w + x) * 4

					_, err = io.ReadFull(r, back[start:start+w*4])
					if err != nil {
						return err
					}
				}

				dirty.add(image.Rect(x, y, x+w, y+h))
			}

			if dirty.n > 0 || cursor != nil {
				c.mutex.Lock()

				if cursor != nil {
					c.cursor = cursor
				}

				if dirty.n > 0 && (c.display != dimensions || resized) {
					c.display = dimensions
					c.pixels = make([]byte, len(back))
					c.dirty.n = 0
					c.dirty.add(dimensions.bounds())
				}

				for _, r := range dirty.rects[:dirty.n] {
					copyRect(c.pixels, back, dimensions, r)

					c.dirty.add(r)
				}

				if c.measure && dirty.n > 0 {
					c.stats.latest = time.Now()
					c.stats.updates++
					c.stats.rawBytes += raw
					c.stats.copiedBytes += copied
					c.stats.copies += copies
					c.stats.decode += c.stats.latest.Sub(started)
				}

				c.mutex.Unlock()
			}

			// Layout-only replies can also change the next resize deadline.
			if c.wake != nil {
				c.wake()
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
