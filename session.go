package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coalaura/contain/internal/openvmm"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/terminal"
	"github.com/coalaura/plain/minimal"
)

const (
	supervisorArgument   = "--contain-session-supervisor"
	processShutdownGrace = openvmm.StopTimeout
)

type supervisedSession struct {
	ctx           context.Context
	cancel        context.CancelFunc
	requested     chan struct{}
	processExited chan struct{}
	requestedAt   time.Time
	once          sync.Once
	startupMutex  sync.Mutex
	stopStartup   context.CancelFunc
	done          chan struct{}
	controlReady  chan *terminal.Resize
	sizes         chan [2]int
	ready         *os.File
	lifetime      *os.File
	stdout        *sessionOutput
	stderr        *sessionOutput
	failure       error
	events        sessionEvents
	terminal      sessionwire.Terminal
}

type sessionEvents struct {
	mutex  sync.Mutex
	output io.Writer
}

type processCleanupError struct {
	err error
}

// The bounded queue keeps a blocked or vanished terminal out of the VM's log
// path. Overflow disconnects the frontend rather than blocking guest shutdown.
type outputChunk struct {
	data  [4096]byte
	count int
}

type sessionOutput struct {
	file         *os.File
	queue        chan outputChunk
	done         chan struct{}
	session      *supervisedSession
	disconnected atomic.Bool
}

var session *supervisedSession

func (failure *processCleanupError) Error() string {
	return "OpenVMM termination could not be confirmed; session resources retained: " + failure.err.Error()
}

func (failure *processCleanupError) Unwrap() error {
	return failure.err
}

func (events *sessionEvents) Write(data []byte) (int, error) {
	events.mutex.Lock()
	defer events.mutex.Unlock()

	if events.output == nil {
		return len(data), nil
	}

	return events.output.Write(data)
}

func (events *sessionEvents) setOutput(output io.Writer) {
	events.mutex.Lock()
	events.output = output
	events.mutex.Unlock()
}

func (session *supervisedSession) requestShutdown() {
	session.once.Do(func() {
		session.startupMutex.Lock()
		defer session.startupMutex.Unlock()

		session.requestedAt = time.Now()
		close(session.requested)

		if session.stopStartup != nil {
			session.stopStartup()
		}
	})
}

func (session *supervisedSession) close() {
	session.cancel()
	session.lifetime.Close()
	session.ready.Close()
	<-session.done
}

func (session *supervisedSession) readLifetime() {
	defer session.requestShutdown()

	var frame [4]byte

	for {
		_, err := io.ReadFull(session.lifetime, frame[:])
		if err != nil {
			return
		}

		columns := int(binary.LittleEndian.Uint16(frame[:2]))
		rows := int(binary.LittleEndian.Uint16(frame[2:]))

		if columns == 0 || rows == 0 {
			return
		}

		// Only the latest dimensions matter while the guest is starting.
		select {
		case <-session.sizes:
		default:
		}

		session.sizes <- [2]int{columns, rows}
	}
}

func (session *supervisedSession) watch() {
	defer close(session.done)

	logger := slog.New(slog.NewJSONHandler(&session.events, nil))

	err := waitHostShutdown(session.ctx, session.requested, session.processExited, session.controlReady, session.stderr, hostShutdownGrace, &session.requestedAt, logger)
	if err != nil && session.ctx.Err() == nil {
		session.failure = err
		session.cancel()
	}
}

func (session *supervisedSession) startupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	startup, cancel := context.WithCancel(ctx)

	session.startupMutex.Lock()
	defer session.startupMutex.Unlock()

	if channelClosed(session.requested) {
		cancel()
	} else {
		session.stopStartup = cancel
	}

	return startup, cancel
}

func (session *supervisedSession) setControl(control *terminal.Resize) {
	session.controlReady <- control

	go func() {
		for {
			select {
			case size := <-session.sizes:
				control.SetSize(size[0], size[1])
			case <-session.ctx.Done():
				return
			}
		}
	}()
}

func (output *sessionOutput) Write(data []byte) (int, error) {
	length := len(data)

	for len(data) != 0 {
		if output.disconnected.Load() {
			return length, nil
		}

		var chunk outputChunk

		chunk.count = copy(chunk.data[:], data)
		data = data[chunk.count:]

		select {
		case output.queue <- chunk:
		default:
			if !output.enqueue(chunk) {
				return length, nil
			}
		}
	}

	return length, nil
}

func (output *sessionOutput) enqueue(chunk outputChunk) bool {
	timer := time.NewTimer(shutdownGrace)
	defer timer.Stop()

	select {
	case output.queue <- chunk:
		return true
	case <-output.session.requested:
	case <-timer.C:
	}

	output.disconnected.Store(true)
	output.session.requestShutdown()

	return false
}

func (output *sessionOutput) forward() {
	defer close(output.done)

	for chunk := range output.queue {
		_, err := output.file.Write(chunk.data[:chunk.count])
		if err != nil {
			output.disconnected.Store(true)
			output.session.requestShutdown()

			return
		}
	}
}

func (output *sessionOutput) flush() {
	close(output.queue)

	timer := time.NewTimer(shutdownGrace)
	defer timer.Stop()

	select {
	case <-output.done:
	case <-timer.C:
	}
}

func initializeSupervisor() error {
	if len(os.Args) < 7 {
		return errors.New("invalid internal session invocation")
	}

	colored, err := strconv.ParseBool(os.Args[4])
	if err != nil {
		return fmt.Errorf("invalid session color mode: %w", err)
	}

	if os.Args[2] == "0" {
		var frame [16]byte

		_, err := io.ReadFull(os.Stdin, frame[:])
		if err != nil {
			return fmt.Errorf("receive session pipes: %w", err)
		}

		os.Args[2] = strconv.FormatUint(binary.LittleEndian.Uint64(frame[:8]), 10)
		os.Args[3] = strconv.FormatUint(binary.LittleEndian.Uint64(frame[8:]), 10)
	}

	lifetime, err := inheritedSessionPipe(os.Args[2])
	if err != nil {
		return err
	}

	ready, err := inheritedSessionPipe(os.Args[3])
	if err != nil {
		lifetime.Close()

		return err
	}

	err = isolateSupervisor()
	if err != nil {
		lifetime.Close()
		ready.Close()

		return err
	}

	ctx, cancel := context.WithCancel(context.Background())

	session = &supervisedSession{
		ctx:           ctx,
		cancel:        cancel,
		requested:     make(chan struct{}),
		processExited: make(chan struct{}),
		done:          make(chan struct{}),
		controlReady:  make(chan *terminal.Resize, 1),
		sizes:         make(chan [2]int, 1),
		ready:         ready,
		lifetime:      lifetime,
		terminal:      sessionwire.Terminal{Term: os.Args[5], ColorTerm: os.Args[6]}.Normalize(),
	}

	session.stdout = newSessionOutput(os.Stdout, session)
	session.stderr = newSessionOutput(os.Stderr, session)

	colorMode := minimal.ColorNever

	if colored {
		colorMode = minimal.ColorAlways
	}

	log = minimal.New(minimal.WithTarget(session.stderr), minimal.WithErrorTarget(session.stderr), minimal.WithColor(colorMode))

	os.Args = append(os.Args[:1], os.Args[7:]...)

	go session.readLifetime()
	go session.watch()

	return nil
}

func sessionColorArgument() string {
	logger := minimal.New(minimal.ToStdErr())

	var output strings.Builder

	// Capture a color-only write after minimal has inspected the real stderr.
	// Retargeting preserves its cached automatic color decision.
	minimal.WithTarget(&output)(logger)
	logger.Write("\x1b[0m")

	return strconv.FormatBool(output.Len() != 0)
}

func inheritedSessionPipe(value string) (*os.File, error) {
	handle, err := strconv.ParseUint(value, 10, strconv.IntSize)
	if err != nil {
		return nil, fmt.Errorf("invalid session pipe: %w", err)
	}

	err = protectSessionPipe(uintptr(handle))
	if err != nil {
		return nil, err
	}

	return os.NewFile(uintptr(handle), "session"), nil
}

func newSessionOutput(file *os.File, session *supervisedSession) *sessionOutput {
	output := &sessionOutput{
		file:    file,
		queue:   make(chan outputChunk, 256),
		done:    make(chan struct{}),
		session: session,
	}

	go output.forward()

	return output
}
