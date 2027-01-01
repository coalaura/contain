package desktop

import (
	"errors"
	"fmt"

	"github.com/jezek/xgb"
	x "github.com/jezek/xgb/xproto"
)

const windowEventMask = x.EventMaskStructureNotify | x.EventMaskExposure | x.EventMaskKeyPress | x.EventMaskKeyRelease | x.EventMaskButtonPress | x.EventMaskButtonRelease | x.EventMaskPointerMotion | x.EventMaskFocusChange

type window struct {
	conn         *xgb.Conn
	id           x.Window
	gc           x.Gcontext
	depth        byte
	deleteWindow x.Atom
	keys         *x.GetKeyboardMappingReply
	first        x.Keycode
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

	return w, nil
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

	w.first = setup.MinKeycode

	var err error

	w.keys, err = x.GetKeyboardMapping(conn, w.first, byte(setup.MaxKeycode-w.first)+1).Reply()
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

	err = x.CreateWindowChecked(conn, w.depth, w.id, screen.Root, 0, 0, width, height, 0, x.WindowClassInputOutput, screen.RootVisual, x.CwEventMask, []uint32{windowEventMask}).Check()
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

	return x.MapWindowChecked(conn, w.id).Check()
}

func (w *window) close() {
	w.conn.Close()
}

func (w *window) area() size {
	return w.viewport
}

func (w *window) draw(pixels []byte, frame size) {
	width := frame.w
	height := frame.h

	stride := width * 4
	chunk := (65535*4 - 24) / stride

	// Stay within the core X11 request-length limit.
	for y := 0; y < height; y += chunk {
		rows := min(chunk, height-y)

		x.PutImage(w.conn, x.ImageFormatZPixmap, x.Drawable(w.id), w.gc, uint16(width), uint16(rows), 0, int16(y), 0, w.depth, pixels[y*stride:(y+rows)*stride])
	}
}

func (w *window) poll() (event, bool) {
	for {
		input, err := w.conn.PollForEvent()
		if err != nil {
			return event{kind: quit}, true
		}

		switch e := input.(type) {
		case nil:
			return event{}, false
		case x.ClientMessageEvent:
			if e.Format == 32 && x.Atom(e.Data.Data32[0]) == w.deleteWindow {
				return event{kind: quit}, true
			}
		case x.ConfigureNotifyEvent:
			w.viewport = size{int(e.Width), int(e.Height)}

			return event{kind: expose}, true
		case x.ExposeEvent:
			return event{kind: expose}, true
		case x.FocusOutEvent:
			w.buttons = 0

			return event{kind: focusLost}, true
		case x.KeyPressEvent:
			return w.key(e.Detail, true), true
		case x.KeyReleaseEvent:
			return w.key(e.Detail, false), true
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

func (w *window) key(code x.Keycode, down bool) event {
	i := int(code-w.first) * int(w.keys.KeysymsPerKeycode)
	if i >= len(w.keys.Keysyms) {
		return event{}
	}

	return event{kind: keyboard, down: down, key: uint32(w.keys.Keysyms[i])}
}
