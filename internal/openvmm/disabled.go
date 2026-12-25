//go:build !cgo

package openvmm

import (
	"context"
	"errors"
	"io"
)

func ServeFuse(_ uintptr, _ string, _ bool) {}

func run(_ context.Context, _ []string, _ io.Writer, _ string) error {
	return errors.New("embedded OpenVMM is unavailable: build the native library and rebuild Contain with CGO")
}
