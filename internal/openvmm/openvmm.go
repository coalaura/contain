// Package openvmm hosts the statically linked OpenVMM entry point.
package openvmm

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

const StopTimeout = 30 * time.Second

type ExitError struct {
	Code int
}

func (failure *ExitError) Error() string {
	return fmt.Sprintf("OpenVMM exited with status %d", failure.Code)
}

func Run(ctx context.Context, args []string, output io.Writer) error {
	return run(ctx, args, output, "")
}

func RunRPC(ctx context.Context, address string, output io.Writer) error {
	if strings.ContainsRune(address, ',') {
		return fmt.Errorf("OpenVMM cannot represent RPC path %q: commas are unsupported", address)
	}

	args := []string{"--rpc", "path=" + address + ",transport=ttrpc"}
	return run(ctx, args, output, address)
}
