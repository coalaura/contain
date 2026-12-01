package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

func runMaintenanceVM(ctx context.Context, address string, args []string, marker string, timeout time.Duration, output io.Writer) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	processCtx, stopProcess := context.WithCancel(ctx)
	defer stopProcess()

	connectCtx, stopConnect := context.WithCancel(ctx)
	defer stopConnect()

	cmd := exec.CommandContext(processCtx, paths.OpenVMM, args...)

	cmd.Stdout = output
	cmd.Stderr = output
	cmd.WaitDelay = shutdownGrace

	stdinReader, stdinWriter, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("create OpenVMM stdin pipe: %w", err)
	}

	defer stdinReader.Close()
	defer stdinWriter.Close()

	cmd.Stdin = stdinReader

	err = cmd.Start()
	if err != nil {
		return 0, fmt.Errorf("start OpenVMM maintenance VM: %w", err)
	}

	stdinReader.Close()

	exited := make(chan struct{})

	var processErr error

	go func() {
		processErr = cmd.Wait()

		close(exited)
		stopConnect()
	}()

	defer func() {
		stopProcess()
		<-exited
	}()

	con, err := ConnectConsole(connectCtx, address, output)
	if err != nil {
		return 0, startupError(ctx, exited, &processErr, err)
	}

	defer con.Close()

	// Read buffered output even after OpenVMM exits so a fast shutdown cannot
	// hide the final status marker. Nonzero statuses also get a clean shutdown.
	status, tail, err := con.waitForStatus(ctx, timeout, marker)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}

		return 0, fmt.Errorf("wait for maintenance result: %w (console: %s)", err, consoleExcerpt(tail))
	}

	drained := make(chan struct{})

	go func() {
		io.Copy(io.Discard, con.Reader())
		close(drained)
	}()

	defer func() {
		con.Close()
		<-drained
	}()

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()

	select {
	case <-exited:
		if processErr != nil {
			return status, fmt.Errorf("OpenVMM maintenance shutdown: %w", processErr)
		}

		return status, nil
	case <-ctx.Done():
		return status, ctx.Err()
	case <-timer.C:
		return status, fmt.Errorf("maintenance VM did not shut down within %s", 30*time.Second)
	}
}
