// Package openvmm hosts the statically linked OpenVMM entry point.
package openvmm

import (
	"fmt"
	"time"
)

const StopTimeout = 30 * time.Second

type ExitError struct {
	Code int
}

func (failure *ExitError) Error() string {
	return fmt.Sprintf("OpenVMM exited with status %d", failure.Code)
}
