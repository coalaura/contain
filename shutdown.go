package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/coalaura/contain/internal/terminal"
)

const hostShutdownGrace = 30 * time.Second

func waitHostShutdown(ctx context.Context, requested, exited <-chan struct{}, control *terminal.Resize, output io.Writer, grace time.Duration, logger *slog.Logger) error {
	select {
	case <-exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-requested:
	}

	logger.Info("host_shutdown_requested", "grace_seconds", grace.Seconds())

	fmt.Fprintf(output, "\r\nHost shutdown requested. Waiting up to %s for the guest to power off...\r\n", grace)

	shutdownCtx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		if control == nil {
			done <- errors.New("guest control channel is unavailable")

			return
		}

		done <- control.Shutdown(shutdownCtx)
	}()

	defer func() {
		cancel()

		if done != nil {
			<-done
		}
	}()

	for {
		select {
		case <-exited:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-shutdownCtx.Done():
			return fmt.Errorf("guest did not shut down within %s; VM was forcibly stopped", grace)
		case err := <-done:
			done = nil

			logger.Info("guest_shutdown_acknowledgment", "error", err)

			if err != nil {
				fmt.Fprintf(output, "\r\nShutdown request could not be confirmed: %v. Still waiting for guest shutdown.\r\n", err)
			}
		}
	}
}
