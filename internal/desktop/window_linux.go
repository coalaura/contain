package desktop

import (
	"errors"
	"fmt"
	"image"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/render"
	x "github.com/jezek/xgb/xproto"
)

const windowEventMask = x.EventMaskStructureNotify | x.EventMaskExposure | x.EventMaskKeyPress | x.EventMaskKeyRelease | x.EventMaskButtonPress | x.EventMaskButtonRelease | x.EventMaskPointerMotion | x.EventMaskFocusChange

const maxUpload = 65535*4 - 24

type window struct {
	conn         *xgb.Conn
	events       chan xgb.Event
	changed      chan struct{}
	stopped      chan struct{}
	id           x.Window
	gc           x.Gcontext
	depth        byte
	deleteWindow x.Atom
	keys         *keymap
	xkb          byte
	held         [256]uint32
	argb         render.Pictformat
	scratch      []byte
	unmapped     bool
	buttons      byte
	viewport     size
}

func openWindow() (*window, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, fmt.Errorf("open X11 display (or XWayland): %w", err)
	}

	w := &window{conn: conn, viewport: size{width, height}}

	err = w.init()
	if err != nil {
		conn.Close()

		return nil, err
	}

	w.events = make(chan xgb.Event, 256)
	w.changed = make(chan struct{}, 1)
	w.stopped = make(chan struct{})
	go w.readEvents()

	return w, nil
}

func (w *window) readEvents() {
	for {
		e, err := w.conn.WaitForEvent()
		if err != nil {
			e = nil
		}

		select {
		case w.events <- e:
			w.wake()
		case <-w.stopped:
			return
		}

		if e == nil {
			return
		}
	}
}

func (w *window) wake() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *window) wait(delay time.Duration) error {
	if delay < 0 {
		<-w.changed
	} else if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-w.changed:
		case <-timer.C:
		}
	}

	return nil
}

func (*window) drawable() bool {
	return true
}

func (*window) backend() string {
	return "X11"
}

func (w *window) init() error {
	conn := w.conn
	setup := x.Setup(conn)
	screen := setup.DefaultScreen(conn)
	w.depth = screen.RootDepth

	supported := false

	for _, format := range setup.PixmapFormats {
		if format.Depth == w.depth && format.BitsPerPixel == 32 && w.depth == 24 {
			supported = true
		}
	}

	if !supported {
		return errors.New("desktop requires a 24-bit X11 screen")
	}

	err := w.initKeyboard()
	if err != nil {
		return err
	}

	w.id, err = x.NewWindowId(conn)
	if err != nil {
		return err
	}

	w.gc, err = x.NewGcontextId(conn)
	if err != nil {
		return err
	}

	err = x.CreateWindowChecked(conn, w.depth, w.id, screen.Root, 0, 0, width, height, 0, x.WindowClassInputOutput, screen.RootVisual, x.CwBackPixel|x.CwEventMask, []uint32{screen.BlackPixel, windowEventMask}).Check()
	if err != nil {
		return err
	}

	err = x.CreateGCChecked(conn, w.gc, x.Drawable(w.id), 0, nil).Check()
	if err != nil {
		return err
	}

	x.ChangeProperty(conn, x.PropModeReplace, w.id, x.AtomWmName, x.AtomString, 8, 7, []byte("contain"))

	protocols, err := x.InternAtom(conn, false, 12, "WM_PROTOCOLS").Reply()
	if err != nil {
		return err
	}

	del, err := x.InternAtom(conn, false, 16, "WM_DELETE_WINDOW").Reply()
	if err != nil {
		return err
	}

	w.deleteWindow = del.Atom

	data := make([]byte, 4)
	xgb.Put32(data, uint32(w.deleteWindow))

	x.ChangeProperty(conn, x.PropModeReplace, w.id, protocols.Atom, x.AtomAtom, 32, 1, data)

	hints := make([]byte, 18*4)
	xgb.Put32(hints, 16|32)
	xgb.Put32(hints[20:], 640)
	xgb.Put32(hints[24:], 400)
	xgb.Put32(hints[28:], maxDimension)
	xgb.Put32(hints[32:], maxDimension)

	x.ChangeProperty(conn, x.PropModeReplace, w.id, x.AtomWmNormalHints, x.AtomWmSizeHints, 32, 18, hints)

	w.argb = w.cursorFormat()

	err = w.setCursor(&cursorShape{})
	if err != nil {
		return err
	}

	return x.MapWindowChecked(conn, w.id).Check()
}

func (w *window) close() {
	close(w.stopped)
	w.conn.Close()
}

func (w *window) area() size {
	if w.unmapped {
		return size{}
	}

	return w.viewport
}

func putPixels(c *xgb.Conn, drawable x.Drawable, gc x.Gcontext, depth byte, left, top, width, height int, pixels []byte) {
	stride := width * 4

	for y := 0; y < height; {
		rows := min(maxUpload/stride, height-y)
		x.PutImage(c, x.ImageFormatZPixmap, drawable, gc, uint16(width), uint16(rows), int16(left), int16(top+y), 0, depth, pixels[y*stride:(y+rows)*stride])
		y += rows
	}
}

func (w *window) draw(s surface, dest image.Rectangle, d damage) error {
	drawable := x.Drawable(w.id)

	if w.scratch == nil {
		w.scratch = make([]byte, maxUpload)
	}

	scaled := dest != s.frame.bounds()

	if dest.Dx()*4 > maxUpload {
		return errors.New("X11 desktop too wide")
	}

	if d.rects[0] == s.frame.bounds() && dest != w.viewport.bounds() {
		// Clear only the bars. Do not flash a blank frame while resizing.
		bars := []image.Rectangle{
			image.Rect(0, 0, w.viewport.w, dest.Min.Y), image.Rect(0, dest.Max.Y, w.viewport.w, w.viewport.h),
			image.Rect(0, dest.Min.Y, dest.Min.X, dest.Max.Y), image.Rect(dest.Max.X, dest.Min.Y, w.viewport.w, dest.Max.Y),
		}

		for _, bar := range bars {
			if !bar.Empty() {
				x.ClearArea(w.conn, false, w.id, int16(bar.Min.X), int16(bar.Min.Y), uint16(bar.Dx()), uint16(bar.Dy()))
			}
		}
	}

	for _, r := range d.rects[:d.n] {
		if !scaled && r.Dx() == s.frame.w {
			putPixels(w.conn, drawable, w.gc, w.depth, 0, r.Min.Y, r.Dx(), r.Dy(), s.pixels[4*r.Min.Y*s.frame.w:])

			continue
		}

		if scaled {
			// Round up at each edge to match the inverse nearest-pixel
			// transform below. A source rectangle can shrink to zero pixels.
			r = image.Rect(
				(r.Min.X*dest.Dx()+s.frame.w-1)/s.frame.w,
				(r.Min.Y*dest.Dy()+s.frame.h-1)/s.frame.h,
				(r.Max.X*dest.Dx()+s.frame.w-1)/s.frame.w,
				(r.Max.Y*dest.Dy()+s.frame.h-1)/s.frame.h,
			).Add(dest.Min)

			if r.Empty() {
				continue
			}
		}

		stride := r.Dx() * 4

		for top := r.Min.Y; top < r.Max.Y; {
			rows := min(maxUpload/stride, r.Max.Y-top)

			for i := range rows {
				row := w.scratch[i*stride : (i+1)*stride]

				if !scaled {
					start := 4 * ((top+i)*s.frame.w + r.Min.X)
					copy(row, s.pixels[start:start+stride])

					continue
				}

				sourceY := (top + i - dest.Min.Y) * s.frame.h / dest.Dy()

				for col := range r.Dx() {
					start := 4 * (sourceY*s.frame.w + (r.Min.X+col-dest.Min.X)*s.frame.w/dest.Dx())
					copy(row[4*col:4*col+4], s.pixels[start:start+4])
				}
			}

			putPixels(w.conn, drawable, w.gc, w.depth, r.Min.X, top, r.Dx(), rows, w.scratch[:rows*stride])

			top += rows
		}
	}

	return nil
}

func (w *window) poll() (event, bool) {
	for {
		var input xgb.Event

		select {
		case input = <-w.events:
		default:
			return event{}, false
		}

		switch e := input.(type) {
		case nil:
			return event{kind: quit}, true
		case x.ClientMessageEvent:
			if e.Format == 32 && x.Atom(e.Data.Data32[0]) == w.deleteWindow {
				return event{kind: quit}, true
			}
		case x.MapNotifyEvent:
			w.unmapped = false

			return event{kind: expose}, true
		case x.UnmapNotifyEvent:
			w.unmapped = true
			w.buttons = 0

			clear(w.held[:])

			return event{kind: focusLost}, true
		case x.MappingNotifyEvent, x.FocusInEvent:
			// Retain the previous table if a layout change races a remap.
			_ = w.loadKeys()
		case x.ConfigureNotifyEvent:
			w.viewport = size{int(e.Width), int(e.Height)}

			return event{kind: expose}, true
		case x.ExposeEvent:
			return event{kind: expose}, true
		case x.FocusOutEvent:
			clear(w.held[:])

			w.buttons = 0

			return event{kind: focusLost}, true
		case x.KeyPressEvent:
			return w.key(e.Detail, e.State, true), true
		case x.KeyReleaseEvent:
			return w.key(e.Detail, e.State, false), true
		case x.MotionNotifyEvent:
			return event{kind: pointer, buttons: w.buttons, x: int(e.EventX), y: int(e.EventY)}, true
		case x.ButtonPressEvent:
			if e.Detail >= 1 && e.Detail <= 5 {
				w.buttons |= 1 << (e.Detail - 1)
			}

			return event{kind: pointer, buttons: w.buttons, x: int(e.EventX), y: int(e.EventY)}, true
		case x.ButtonReleaseEvent:
			if e.Detail >= 1 && e.Detail <= 5 {
				w.buttons &^= 1 << (e.Detail - 1)
			}

			return event{kind: pointer, buttons: w.buttons, x: int(e.EventX), y: int(e.EventY)}, true
		}
	}
}

func (w *window) title(text string) {
	x.ChangeProperty(w.conn, x.PropModeReplace, w.id, x.AtomWmName, x.AtomString, 8, uint32(len(text)), []byte(text))
}
