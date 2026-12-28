package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/openvmm"
	"github.com/coalaura/contain/internal/terminal"
)

const (
	shutdownGrace        = 2 * time.Second
	networkShutdownGrace = 10 * time.Second
	hostShutdownGrace    = 30 * time.Second
	sessionCleanupGrace  = 30 * time.Second
	sessionWriteTimeout  = 5 * time.Second

	// Allow one graceful poweroff, native stop and gateway drain, then
	// FUSE shutdown, stdout/stderr flushes and supervisor exit.
	supervisorShutdownGrace = hostShutdownGrace + openvmm.StopTimeout + network.ShutdownTimeout + 4*shutdownGrace

	// The last session also waits for the VM before receiving its exit frame.
	sessionShutdownGrace  = sessionCleanupGrace + network.ShutdownTimeout + shutdownGrace + sessionWriteTimeout
	frontendShutdownGrace = sessionShutdownGrace + supervisorShutdownGrace
)

func (con *console) poweroffAfterBootstrapFailure(ctx context.Context, exited <-chan struct{}) error {
	shutdown, cancel := context.WithTimeout(ctx, hostShutdownGrace)
	defer cancel()

	err := con.sendLine(shutdown, "cd /; : > /run/contain-poweroff; sync; poweroff")
	if err != nil {
		return fmt.Errorf("request guest poweroff after bootstrap failure: %w", err)
	}

	// Keep draining the UART, but only VM exit confirms shutdown. The
	// console can disconnect before poweroff or outlive the VM.
	drained := make(chan struct{})

	go func() {
		defer close(drained)

		io.Copy(io.Discard, con.Reader())
	}()

	select {
	case <-exited:
	case <-shutdown.Done():
		err = fmt.Errorf("wait for guest poweroff after bootstrap failure: %w", shutdown.Err())
	}

	con.Close()
	<-drained

	return err
}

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
