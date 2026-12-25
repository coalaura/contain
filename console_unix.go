//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/coalaura/contain/internal/pathutil"
)

func consoleAddress() (string, func(), error) {
	directory, err := os.MkdirTemp("", "ct-")
	if err != nil {
		return "", nil, fmt.Errorf("create console directory: %w", err)
	}

	cleanup := func() {
		os.RemoveAll(directory)
	}

	address := filepath.Join(directory, "tty")

	err = pathutil.ValidateSocketPaths(address)
	if err != nil {
		cleanup()

		return "", nil, err
	}

	return address, cleanup, nil
}

func dialConsole(ctx context.Context, address string) (consoleConn, error) {
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}

	return dialer.DialContext(ctx, "unix", address)
}

func consoleNotReady(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func consoleDisconnected(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}
