package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/plain/minimal"
)

const (
	signalNone consoleSignal = iota
	signalLogin
	signalPassword
	signalShell
	signalRejected
)

type console struct {
	conn       consoleConn
	reader     *bufio.Reader
	exitMarker string
}

type consoleConn interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

type consoleSignal uint8

type bootStage struct {
	suffix string
	name   string
}

var ansiCSI = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func (c *console) Close() error {
	return c.conn.Close()
}

func (c *console) Reader() io.Reader {
	return c.reader
}

func (c *console) Writer() io.Writer {
	return c.conn
}

func (c *console) waitSignal(ctx context.Context, timeout time.Duration, detect func(*consolePrompt) consoleSignal) (consoleSignal, error) {
	var prompt consolePrompt

	event, _, err := c.readUntil(ctx, timeout, func(character byte) (bool, consoleSignal) {
		if !prompt.push(character) {
			return false, signalNone
		}

		value := detect(&prompt)

		return value != signalNone, value
	})

	return event, err
}

func (c *console) readUntil(ctx context.Context, timeout time.Duration, match func(byte) (bool, consoleSignal)) (consoleSignal, []byte, error) {
	if ctx.Err() != nil {
		return signalNone, nil, ctx.Err()
	}

	deadline := time.Now().Add(timeout)

	d, ok := ctx.Deadline()
	if ok && d.Before(deadline) {
		deadline = d
	}

	err := c.conn.SetReadDeadline(deadline)
	if err != nil {
		return signalNone, nil, err
	}

	canceled := make(chan struct{})

	stop := context.AfterFunc(ctx, func() {
		c.conn.SetReadDeadline(time.Now())

		close(canceled)
	})

	defer func() {
		if !stop() {
			<-canceled
		}

		c.conn.SetReadDeadline(time.Time{})
	}()

	tail := make([]byte, 0, 8192)

	for {
		b, err := c.reader.ReadByte()
		if err != nil {
			if ctx.Err() != nil && errors.Is(err, os.ErrDeadlineExceeded) {
				err = ctx.Err()
			}

			return signalNone, tail, err
		}

		if len(tail) == cap(tail) {
			copy(tail, tail[4096:])

			tail = tail[:4096]
		}

		tail = append(tail, b)

		ok, event := match(b)
		if ok {
			return event, tail, nil
		}
	}
}

func (c *console) sendLine(ctx context.Context, text string) error {
	return c.send(ctx, text+"\n")
}

func (c *console) send(ctx context.Context, text string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	deadline := time.Now().Add(5 * time.Second)

	d, ok := ctx.Deadline()
	if ok && d.Before(deadline) {
		deadline = d
	}

	err := c.conn.SetWriteDeadline(deadline)
	if err != nil {
		return err
	}

	canceled := make(chan struct{})

	stop := context.AfterFunc(ctx, func() {
		c.conn.SetWriteDeadline(time.Now())

		close(canceled)
	})

	defer func() {
		if !stop() {
			<-canceled
		}

		c.conn.SetWriteDeadline(time.Time{})
	}()

	_, err = io.WriteString(c.conn, text)
	if ctx.Err() != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		return ctx.Err()
	}

	return err
}

func ConnectConsole(ctx context.Context, address string, output io.Writer) (*console, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var lastErr error

	for {
		conn, err := dialConsole(ctx, address)
		if err == nil {
			return newConsole(conn, output), nil
		}

		lastErr = err

		if ctx.Err() != nil {
			return nil, fmt.Errorf("connect to guest console %s: %w (last dial: %v)", address, ctx.Err(), lastErr)
		}

		if !consoleNotReady(err) {
			return nil, fmt.Errorf("connect to guest console %s: %w", address, err)
		}

		timer := time.NewTimer(100 * time.Millisecond)

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, fmt.Errorf("connect to guest console %s: %w (last dial: %v)", address, ctx.Err(), lastErr)
		case <-timer.C:
		}
	}
}

// Measure the first byte observed by the prompt reader relative to ResumeVM.
// Only counts and timings belong in the health log, never the console text.
func (c *console) waitLoginPrompt(ctx context.Context, timeout time.Duration, logger *slog.Logger, resume time.Time) error {
	var (
		prompt   consolePrompt
		received int64
	)

	// Services can run in parallel. Report each fixed milestone once.
	last := "resume"

	stages := [...]bootStage{
		{"mounting root:", "root_mount"},
		{"mounting root: ok", "root_mounted"},
		{"initdc: rtc kernel", "rtc_kernel"},
		{"initdc: rtc default", "rtc_default"},
		{"openrc ", "openrc"},
		{"scanning hardware for mdev", "mdev"},
		{"loading modules", "modules"},
		{"setting system clock", "hwclock"},
		{"remounting filesystems", "remount"},
		{"mounting local filesystems", "localmount"},
		{"seeding random number", "seedrng"},
		{"cleaning /tmp directory", "bootmisc"},
		{"starting networking", "networking"},
		{"starting busybox syslog", "syslog"},
	}

	_, _, err := c.readUntil(ctx, timeout, func(character byte) (bool, consoleSignal) {
		received++

		if received == 1 {
			last = "first_byte"
			logger.Info("console_first_byte", "elapsed_ms", time.Since(resume).Milliseconds())
		}

		if !prompt.push(character) {
			return false, signalNone
		}

		for i, stage := range stages {
			if stage.suffix != "" && prompt.suffix(stage.suffix) {
				last = stage.name
				logger.Info("guest_boot_stage", "stage", last, "elapsed_ms", time.Since(resume).Milliseconds())
				stages[i].suffix = ""

				break
			}
		}

		return prompt.login(), signalLogin
	})

	elapsed := time.Since(resume).Milliseconds()

	if err == nil {
		logger.Info("console_login_prompt", "elapsed_ms", elapsed, "bytes", received)

		return nil
	}

	if ctx.Err() != nil || !errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("wait for guest login prompt: %w", err)
	}

	logger.Warn("console_login_timeout", "elapsed_ms", elapsed, "bytes", received, "last_stage", last)

	if received == 0 {
		return fmt.Errorf("wait for guest login prompt: console connected but received no bytes in %s: %w", timeout, err)
	}

	return fmt.Errorf("wait for guest login prompt: received %d bytes in %s without recognizing a login prompt (last stage %s): %w", received, timeout, last, err)
}

// OpenVMM connects during CreateVM. Accept while paused to avoid losing boot output.
func openBootConsole(ctx context.Context, address string, createVM func() error) (consoleConn, error) {
	listener, err := listenGuest(address)
	if err != nil {
		return nil, fmt.Errorf("listen for guest boot console: %w", err)
	}

	defer listener.Close()

	err = createVM()
	if err != nil {
		return nil, fmt.Errorf("create OpenVMM VM: %w", err)
	}

	conn, err := acceptGuest(ctx, listener)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, fmt.Errorf("accept guest boot console before resume: %w", err)
	}

	return conn, nil
}

func newConsole(conn consoleConn, output io.Writer) *console {
	// Log before buffering so startup and read-ahead bytes are recorded exactly once.
	return &console{conn: conn, reader: bufio.NewReader(io.TeeReader(conn, output))}
}

func loginGuest(ctx context.Context, con *console, login appconfig.Login, timer *minimal.Timer, logger *slog.Logger, resume time.Time) error {
	if login.Username == "" {
		login.Username = "root"
	}

	if strings.ContainsAny(login.Username, "\r\n\x00") || login.Username == "" {
		return errors.New("invalid guest username")
	}

	err := con.waitLoginPrompt(ctx, 90*time.Second, logger, resume)
	if err != nil {
		return err
	}

	logStartupStep(timer, "Authenticating guest...")

	err = con.sendLine(ctx, login.Username)
	if err != nil {
		return fmt.Errorf("send guest username: %w", err)
	}

	state, err := con.waitSignal(ctx, 20*time.Second, func(prompt *consolePrompt) consoleSignal {
		switch {
		case prompt.rejected():
			return signalRejected
		case prompt.password():
			return signalPassword
		case prompt.shell():
			return signalShell
		}

		return signalNone
	})

	if err != nil {
		return fmt.Errorf("wait for guest authentication response: %w", err)
	}

	if state == signalRejected {
		return errors.New("guest rejected username")
	}

	if state == signalPassword {
		if login.Password == "" {
			return errors.New("guest requires a password but no password was configured")
		}

		if strings.ContainsAny(login.Password, "\r\n\x00") {
			return errors.New("guest password cannot contain CR, LF or NUL for console login")
		}

		err = con.sendLine(ctx, login.Password)
		if err != nil {
			return fmt.Errorf("send guest password: %w", err)
		}

		state, err = con.waitSignal(ctx, 20*time.Second, func(prompt *consolePrompt) consoleSignal {
			switch {
			case prompt.rejected(), prompt.login():
				return signalRejected
			case prompt.shell():
				return signalShell
			}

			return signalNone
		})

		if err != nil {
			return fmt.Errorf("wait for shell after password authentication: %w", err)
		}

		if state == signalRejected {
			return errors.New("guest rejected credentials")
		}
	}

	return nil
}

func initializeGuestMounts(ctx context.Context, con *console, mounts []mount.Mount) error {
	directory := "/"

	if len(mounts) > 0 {
		directory = mounts[0].GuestPath
	}

	command := guestAgentCommand + " --mounts && cd " + shellQuote(directory)

	err := con.runShell(ctx, command)
	if err != nil {
		return fmt.Errorf("prepare guest mounts and change directory to %s: %w", directory, err)
	}

	return nil
}
