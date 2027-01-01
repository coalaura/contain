//go:build !linux && (!windows || !cgo)

package desktop

import (
	"errors"
	"image"
)

type window struct{}

func openWindow() (window, error) {
	return window{}, errors.New("desktop viewer unavailable on this build")
}

func (window) close() {}

func (window) poll() (event, bool) {
	return event{}, false
}

func (window) draw(surface, image.Rectangle, damage) error {
	return nil
}

func (window) localCursor() bool {
	return false
}

func (window) setCursor(*cursorShape) error {
	return nil
}

func (window) area() size {
	return size{}
}
