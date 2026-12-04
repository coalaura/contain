package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/coalaura/contain/internal/terminal"
)

const hostShutdownGrace = 30 * time.Second

func waitHostShutdown(ctx context.Context, requested, exited <-chan struct{}, ready <-chan *terminal.Resize, output io.Writer, grace time.Duration, requestedAt *time.Time, logger *slog.Logger) error {
	select {
	case <-exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-requested:
	}

	shutdownCtx, cancel := context.WithDeadline(ctx, requestedAt.Add(grace))
	defer cancel()

	logger.Info("host_shutdown_requested", "grace_seconds", grace.Seconds())

	fmt.Fprintf(output, "\r\nHost shutdown requested. Waiting up to %s for the guest to power off...\r\n", grace)

	done := make(chan error, 1)

	go func() {
		select {
		case control := <-ready:
			done <- control.Shutdown(shutdownCtx)
		case <-shutdownCtx.Done():
			done <- shutdownCtx.Err()
		}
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
			return fmt.Errorf("guest did not shut down within %s; requesting forced termination", grace)
		case err := <-done:
			done = nil

			logger.Info("guest_shutdown_acknowledgment", "error", err)

			if err != nil {
				fmt.Fprintf(output, "\r\nShutdown request could not be confirmed: %v. Still waiting for guest shutdown.\r\n", err)
			}
		}
	}
}
