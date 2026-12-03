package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/coalaura/contain/internal/health"
)

func startGuestHealth(ctx context.Context, con *console, address string, logger *slog.Logger) func() {
	control, err := ConnectConsole(ctx, address, io.Discard)
	if err != nil {
		logger.Warn("health_unavailable", "error", err)

		return func() {}
	}

	err = con.runShell(ctx, guestResizeCommand+" --health")
	if err != nil {
		control.Close()

		logger.Warn("health_unavailable", "error", err)

		return func() {}
	}

	monitorCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		monitorGuestHealth(monitorCtx, control.conn, logger)
	}()

	return func() {
		cancel()
		control.Close()
		<-done
	}
}

func monitorGuestHealth(ctx context.Context, connection consoleConn, logger *slog.Logger) {
	started := time.Now()

	var lastSample atomic.Int64

	done := make(chan struct{})

	go func() {
		defer close(done)

		scanner := bufio.NewScanner(connection)
		scanner.Buffer(make([]byte, health.MaxFrame), health.MaxFrame)

		var previous time.Time

		for scanner.Scan() {
			now := time.Now()
			if now.Sub(previous) < health.Interval/2 {
				continue
			}

			var sample health.Sample

			err := json.Unmarshal(scanner.Bytes(), &sample)
			if err != nil || sample.MemoryKiB == nil {
				logger.Warn("health_invalid_sample")

				return
			}

			previous = now
			lastSample.Store(now.Sub(started).Nanoseconds())

			logger.Info("guest_health", "guest", &sample)
		}

		if ctx.Err() == nil {
			logger.Warn("health_disconnected", "error", scanner.Err())
		}
	}()

	defer func() {
		connection.Close()
		<-done
	}()

	ticker := time.NewTicker(health.Interval)
	defer ticker.Stop()

	stale := false
	previous := started

	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			now := time.Now()

			age := max(0, now.Sub(started)-time.Duration(lastSample.Load()))
			if age >= 3*health.Interval {
				logger.Warn("health_stale", "sample_age_seconds", age.Seconds(), "host_interval_seconds", now.Sub(previous).Seconds())
				stale = true
			} else if stale {
				logger.Info("health_recovered", "sample_age_seconds", age.Seconds())
				stale = false
			}

			previous = now
		}
	}
}
