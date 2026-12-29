package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/openvmm"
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

	err := con.sendLine(shutdown, "cd /; : > /run/initdc-poweroff; sync; poweroff")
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

func (session *supervisedSession) waitHostShutdown(grace time.Duration, logger *slog.Logger) error {
	ctx := session.ctx

	var deadline time.Time

	select {
	case <-session.processExited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-session.commandExited:
		// Only temporary VMs use the console exit marker. Receiving the entire
		// marker before requesting poweroff orders console output before teardown.
		deadline = time.Now().Add(grace)

		logger.Info("command_shutdown_requested", "grace_seconds", grace.Seconds())
	case <-session.requested:
		deadline = session.requestedAt.Add(grace)

		logger.Info("host_shutdown_requested", "grace_seconds", grace.Seconds())

		fmt.Fprintf(session.stderr, "\r\nHost shutdown requested. Waiting up to %s for the guest to power off...\r\n", grace)
	}

	shutdownCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		select {
		case control := <-session.controlReady:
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
		case <-session.processExited:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-shutdownCtx.Done():
			return fmt.Errorf("guest did not shut down within %s; requesting forced termination", grace)
		case err := <-done:
			done = nil

			logger.Info("guest_shutdown_acknowledgment", "error", err)

			if err != nil {
				fmt.Fprintf(session.stderr, "\r\nShutdown request could not be confirmed: %v. Still waiting for guest shutdown.\r\n", err)
			}
		}
	}
}
