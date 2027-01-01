package desktop

import (
	"github.com/jezek/xgb/render"
	x "github.com/jezek/xgb/xproto"
)

func (w *window) localCursor() bool {
	return w.argb != 0
}

func (w *window) cursorFormat() render.Pictformat {
	if render.Init(w.conn) != nil {
		return 0
	}

	version, err := render.QueryVersion(w.conn, 0, 11).Reply()
	if err != nil || version.MajorVersion == 0 && version.MinorVersion < 5 {
		return 0
	}

	formats, err := render.QueryPictFormats(w.conn).Reply()
	if err != nil {
		return 0
	}

	argb := render.Directformat{AlphaShift: 24, AlphaMask: 255, RedShift: 16, RedMask: 255, GreenShift: 8, GreenMask: 255, BlueMask: 255}

	for _, f := range formats.Formats {
		if f.Depth == 32 && f.Direct == argb {
			return f.Id
		}
	}

	return 0
}

func (w *window) setCursor(shape *cursorShape) error {
	c := w.conn

	cursor, err := x.NewCursorId(c)
	if err != nil {
		return err
	}

	pixmap, err := x.NewPixmapId(c)
	if err != nil {
		return err
	}

	drawable := x.Drawable(pixmap)
	width := uint16(shape.w)
	height := uint16(shape.h)
	depth := byte(32)

	if len(shape.pixels) == 0 {
		width = 1
		height = 1
		depth = 1
	}

	err = x.CreatePixmapChecked(c, depth, pixmap, x.Drawable(w.id), width, height).Check()
	if err != nil {
		return err
	}

	defer x.FreePixmap(c, pixmap)

	gc, err := x.NewGcontextId(c)
	if err != nil {
		return err
	}

	err = x.CreateGCChecked(c, gc, drawable, 0, nil).Check()
	if err != nil {
		return err
	}

	defer x.FreeGC(c, gc)

	if depth == 1 {
		// Hide the native pointer when the server composites it or requests
		// an invisible shape.
		x.PolyFillRectangle(c, drawable, gc, []x.Rectangle{{Width: 1, Height: 1}})

		err = x.CreateCursorChecked(c, cursor, pixmap, pixmap, 0, 0, 0, 0, 0, 0, 0, 0).Check()
	} else {
		picture, e := render.NewPictureId(c)
		if e != nil {
			return e
		}

		putPixels(c, drawable, gc, depth, 0, 0, int(width), int(height), shape.pixels)

		err = render.CreatePictureChecked(c, picture, drawable, w.argb, 0, nil).Check()
		if err != nil {
			return err
		}

		defer render.FreePicture(c, picture)

		err = render.CreateCursorChecked(c, cursor, picture, uint16(shape.hot.X), uint16(shape.hot.Y)).Check()
	}

	if err != nil {
		return err
	}

	// The window retains the cursor until it is replaced.
	defer x.FreeCursor(c, cursor)

	return x.ChangeWindowAttributesChecked(c, w.id, x.CwCursor, []uint32{uint32(cursor)}).Check()
}
