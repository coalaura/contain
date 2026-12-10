//go:build !cgo

package openvmm

import (
	"context"
	"errors"
	"io"
)

func Run(_ context.Context, _ []string, _ io.Writer) error {
	return errors.New("embedded OpenVMM is unavailable: build the native library and rebuild Contain with CGO")
}
