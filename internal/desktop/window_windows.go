//go:build cgo

package desktop

/*
#cgo LDFLAGS: -luser32 -lgdi32
typedef struct { int kind,down,buttons,x,y; unsigned int key; } input_event;
int desktop_open(int width,int height);
input_event desktop_poll(void);
int desktop_draw(void *pixels,int width,int height,int left,int top,int dw,int dh,int x,int y,int w,int h);
int desktop_cursor(void *pixels,int width,int height,int x,int y);
void desktop_area(int *width,int *height);
void desktop_close(void);
*/
import "C"

import (
	"errors"
	"image"
	"unsafe"
)

type window struct{}

func openWindow() (window, error) {
	if C.desktop_open(width, height) == 0 {
		return window{}, errors.New("create desktop window")
	}

	return window{}, nil
}

func (window) close() {
	C.desktop_close()
}

func (window) area() size {
	var (
		w C.int
		h C.int
	)

	C.desktop_area(&w, &h)

	return size{int(w), int(h)}
}

func (window) localCursor() bool {
	return true
}

func (window) setCursor(shape *cursorShape) error {
	if C.desktop_cursor(unsafe.Pointer(unsafe.SliceData(shape.pixels)), C.int(shape.w), C.int(shape.h), C.int(shape.hot.X), C.int(shape.hot.Y)) == 0 {
		return errors.New("CreateIconIndirect failed")
	}

	return nil
}

func (window) draw(s surface, dest image.Rectangle, d damage) error {
	for _, r := range d.rects[:d.n] {
		if C.desktop_draw(unsafe.Pointer(&s.pixels[0]), C.int(s.frame.w), C.int(s.frame.h), C.int(dest.Min.X), C.int(dest.Min.Y), C.int(dest.Dx()), C.int(dest.Dy()), C.int(r.Min.X), C.int(r.Min.Y), C.int(r.Dx()), C.int(r.Dy())) == 0 {
			return errors.New("paint desktop window failed")
		}
	}

	return nil
}

func (window) poll() (event, bool) {
	e := C.desktop_poll()
	return event{kind: eventKind(e.kind), down: e.down != 0, buttons: byte(e.buttons), key: uint32(e.key), x: int(e.x), y: int(e.y)}, e.kind != 0
}
