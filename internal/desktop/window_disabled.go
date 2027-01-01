//go:build !linux && (!windows || !cgo)

package desktop

import "errors"

type window struct{}

func openWindow() (window, error) {
	return window{}, errors.New("desktop viewer unavailable on this build")
}

func (window) close() {}

func (window) poll() (event, bool) {
	return event{}, false
}

func (window) draw([]byte, size) {}

func (window) area() size {
	return size{}
}
