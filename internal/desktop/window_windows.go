//go:build cgo

package desktop

/*
#cgo LDFLAGS: -luser32 -lgdi32 -ld3d11 -ldxguid -ld3dcompiler_47
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
typedef struct { int kind,down,buttons,x,y; unsigned int key; } input_event;
long desktop_open(int width,int height);
input_event desktop_poll(void);
long desktop_draw(void *pixels,int width,int height,const RECT *regions,int count);
void desktop_wake(void);
void desktop_title(const char *text);
int desktop_wait(unsigned int timeout);
int present_ready(void);
int present_warp(void);
int desktop_cursor(void *pixels,int width,int height,int x,int y);
void desktop_area(int *width,int *height);
void desktop_close(void);
*/
import "C"

import (
	"errors"
	"fmt"
	"image"
	"sync"
	"time"
	"unsafe"
)

type window struct {
	mu     sync.Mutex
	closed bool
}

func openWindow() (*window, error) {
	hr := C.desktop_open(width, height)
	if hr < 0 {
		return nil, fmt.Errorf("open D3D11 desktop window: HRESULT 0x%08x", uint32(hr))
	}
	return &window{}, nil
}

func (w *window) close() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true
	C.desktop_close()
}

func (w *window) wake() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		C.desktop_wake()
	}
}

func (*window) wait(delay time.Duration) error {
	ms := ^uint32(0)
	if delay >= 0 {
		ms = uint32((delay + time.Millisecond - 1) / time.Millisecond)
	}
	if C.desktop_wait(C.uint(ms)) == 0 {
		return errors.New("wait for desktop events")
	}
	return nil
}

func (*window) drawable() bool {
	return C.present_ready() != 0
}
func (*window) backend() string {
	if C.present_warp() != 0 {
		return "D3D11/WARP"
	}
	return "D3D11"
}

func (*window) area() size {
	var (
		w C.int
		h C.int
	)

	C.desktop_area(&w, &h)

	return size{int(w), int(h)}
}

func (*window) localCursor() bool {
	return true
}

func (*window) setCursor(shape *cursorShape) error {
	if C.desktop_cursor(unsafe.Pointer(unsafe.SliceData(shape.pixels)), C.int(shape.w), C.int(shape.h), C.int(shape.hot.X), C.int(shape.hot.Y)) == 0 {
		return errors.New("CreateIconIndirect failed")
	}

	return nil
}

func (*window) draw(s surface, dest image.Rectangle, d damage) error {
	var regions [1 + len(d.rects)]C.RECT
	regions[0] = rect(dest)

	for i, r := range d.rects[:d.n] {
		regions[i+1] = rect(r)
	}

	hr := C.desktop_draw(unsafe.Pointer(&s.pixels[0]), C.int(s.frame.w), C.int(s.frame.h), &regions[0], C.int(d.n))
	if hr < 0 {
		return fmt.Errorf("present desktop: HRESULT 0x%08x", uint32(hr))
	}

	return nil
}

func (*window) poll() (event, bool) {
	e := C.desktop_poll()
	return event{kind: eventKind(e.kind), down: e.down != 0, buttons: byte(e.buttons), key: uint32(e.key), x: int(e.x), y: int(e.y)}, e.kind != 0
}

func (*window) title(text string) {
	buf := C.CString(text)
	defer C.free(unsafe.Pointer(buf))

	C.desktop_title(buf)
}

func rect(r image.Rectangle) C.RECT {
	return C.RECT{left: C.LONG(r.Min.X), top: C.LONG(r.Min.Y), right: C.LONG(r.Max.X), bottom: C.LONG(r.Max.Y)}
}
