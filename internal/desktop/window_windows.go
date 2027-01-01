//go:build cgo

package desktop

/*
#cgo LDFLAGS: -luser32 -lgdi32
typedef struct { int kind,down,buttons,x,y; unsigned int key; } input_event;
int desktop_open(int width,int height);
input_event desktop_poll(void);
void desktop_draw(void *pixels,int width,int height);
void desktop_area(int *width,int *height);
void desktop_close(void);
*/
import "C"

import (
	"errors"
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

func (window) draw(pixels []byte, frame size) {
	C.desktop_draw(unsafe.Pointer(&pixels[0]), C.int(frame.w), C.int(frame.h))
}

func (window) poll() (event, bool) {
	e := C.desktop_poll()
	return event{kind: eventKind(e.kind), down: e.down != 0, buttons: byte(e.buttons), key: uint32(e.key), x: int(e.x), y: int(e.y)}, e.kind != 0
}
