package main

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coalaura/contain/internal/desktop"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/urfave/cli/v3"
)

const (
	guiUsage       = "contain gui [--image NAME] SESSION"
	viewerArgument = "--contain-desktop-viewer"
)

//go:embed guest/desktop.tar.gz
var desktopRuntime []byte

type desktopSlot struct {
	active atomic.Pointer[desktopLink]
}

type desktopLink struct {
	endpoint sessionwire.Network
	ready    chan error
	cancel   context.CancelFunc
}

func attachDesktop(ctx context.Context, command *cli.Command) error {
	prefix := command.Args().First()
	if command.NArg() != 1 || !validIDPrefix(prefix) {
		return errors.New("expected a session ID: " + guiUsage)
	}

	machines, err := runningVMs(ctx, command)
	if err != nil {
		return err
	}

	var (
		target *runningVM
		id     string
	)

	for i := range machines {
		for _, info := range machines[i].Sessions {
			if strings.HasPrefix(info.ID, prefix) {
				if target != nil {
					return fmt.Errorf("ambiguous session ID %q", prefix)
				}

				target = &machines[i]
				id = info.ID
			}
		}
	}

	if target == nil {
		return fmt.Errorf("no running session matching %q", prefix)
	}

	if target.Temporary {
		return errors.New("temporary sessions require --gui at startup")
	}

	_, err = managementRequest(ctx, target.endpoint, sessionwire.Frame{Kind: "gui", ID: target.ID, Data: []byte(id)}, 65*time.Second)
	return err
}

func (owner *imageSupervisor) openDesktop(vm, id string) error {
	owner.mutex.Lock()
	client := owner.sessions[id]
	valid := vm == owner.vm.ID && !owner.closing && client != nil && client.info.Ready && !channelClosed(client.stop)
	owner.mutex.Unlock()

	if !valid {
		return errors.New("desktop attachment requires an active persistent session")
	}

	link, err := client.desktop.start(owner.network, client.done)
	if err != nil {
		return err
	}

	err = owner.guest.Write(sessionwire.Frame{Kind: "gui", ID: id, Desktop: &link.endpoint})
	if err != nil {
		link.cancel()

		return err
	}

	select {
	case err = <-link.ready:
		return err
	case <-client.done:
		return errors.New("session ended during desktop startup")
	case <-time.After(time.Minute):
		link.cancel()

		return errors.New("desktop startup timed out")
	}
}

// A viewer never owns the session. A disconnect drops just this stream;
// reopening a viewer connects to the same X server and applications.
func (slot *desktopSlot) start(service *network.Service, done <-chan struct{}) (*desktopLink, error) {
	ctx, cancel := context.WithCancel(context.Background())
	link := &desktopLink{endpoint: service.ReserveStream(), ready: make(chan error, 1), cancel: cancel}

	if !slot.active.CompareAndSwap(nil, link) {
		cancel()

		return nil, errors.New("desktop viewer already active")
	}

	listener, err := listenGuest(service.PortPath(link.endpoint.Port))
	if err != nil {
		slot.active.Store(nil)
		cancel()

		return nil, err
	}

	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()

	go func() {
		defer slot.active.Store(nil)
		defer cancel()
		defer listener.Close()

		stop := context.AfterFunc(ctx, func() {
			listener.Close()
		})

		defer stop()

		err := link.serve(ctx, listener)
		if err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "desktop:", err)

			select {
			case link.ready <- err:
			default:
			}
		}
	}()

	return link, nil
}

// The guest can fail before opening the desktop stream. A late reply for
// a previous viewer must never cancel a new attachment to the same session.
func (slot *desktopSlot) failed(port uint32, detail string) {
	link := slot.active.Load()
	if link == nil || link.endpoint.Port != port {
		return
	}

	select {
	case link.ready <- errors.New(detail):
		link.cancel()
	default:
	}
}

func (link *desktopLink) serve(ctx context.Context, listener *net.UnixListener) error {
	deadline := time.Now().Add(45 * time.Second)
	listener.SetDeadline(deadline)
	cached := false

	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return fmt.Errorf("accept desktop: %w", err)
		}

		conn.SetDeadline(time.Now().Add(3 * time.Second))

		token := make([]byte, len(link.endpoint.Token))
		_, err = io.ReadFull(conn, token)

		if err != nil || string(token) != link.endpoint.Token {
			conn.Close()

			if time.Now().After(deadline) {
				return context.DeadlineExceeded
			}

			continue
		}

		defer conn.Close()

		stop := context.AfterFunc(ctx, func() {
			conn.Close()
		})

		defer stop()

		conn.SetDeadline(deadline)

		var need [1]byte

		_, err = io.ReadFull(conn, need[:])
		if err != nil {
			return err
		}

		if need[0] == sessionwire.DesktopCache && cached {
			return errors.New("duplicate desktop cache request")
		}

		if need[0] == sessionwire.DesktopPrivate || need[0] == sessionwire.DesktopCache {
			err = sessionwire.SendBootstrap(conn, func(w io.Writer) error {
				_, err := io.Copy(w, bytes.NewReader(desktopRuntime))
				return err
			})

			if err != nil {
				return fmt.Errorf("transfer desktop: %w", err)
			}
		} else if need[0] != sessionwire.DesktopReady {
			return errors.New("invalid desktop handshake")
		}

		conn.SetDeadline(time.Now().Add(25 * time.Second))

		response, err := sessionwire.Read(conn)
		if err != nil {
			return err
		}

		if need[0] == sessionwire.DesktopCache && response.Kind == "cached" {
			// The broker writes the cache. Only the session handles RFB.
			cached = true
			stop()
			conn.Close()

			continue
		}

		listener.Close()

		if response.Kind != "desktop" {
			return fmt.Errorf("guest desktop: %s", response.Error)
		}

		return link.view(ctx, conn)
	}
}

// Keep native GUI calls and display-server failures outside the VM process.
// Only RFB traffic crosses these pipes. Never route pixels to the terminal log.
func (link *desktopLink) view(ctx context.Context, conn net.Conn) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	command := exec.CommandContext(ctx, exe, viewerArgument)
	configureViewer(command)

	// Keep the readiness marker off the binary RFB stream.
	status, err := command.StderrPipe()
	if err != nil {
		return err
	}

	defer status.Close()

	input, err := command.StdinPipe()
	if err != nil {
		return err
	}

	defer input.Close()

	output, err := command.StdoutPipe()
	if err != nil {
		return err
	}

	defer output.Close()

	err = command.Start()
	if err != nil {
		return err
	}

	defer func() {
		command.Process.Kill()
		command.Wait()
	}()

	painted := make(chan error, 1)

	go func() {
		painted <- viewerReady(status)
		io.Copy(os.Stderr, status)
	}()

	ready := make(chan error, 1)

	go func() {
		var started [1]byte

		_, err := io.ReadFull(output, started[:])
		if err == nil && started[0] != 1 {
			err = errors.New("invalid viewer response")
		}

		ready <- err
	}()

	select {
	case err = <-ready:
		if err != nil {
			select {
			case detail := <-painted:
				if detail != nil {
					return detail
				}
			case <-time.After(time.Second):
			}

			return fmt.Errorf("open native desktop window: %w", err)
		}
	case <-time.After(10 * time.Second):
		return errors.New("desktop window startup timed out")
	case <-ctx.Done():
		return ctx.Err()
	}

	_, err = conn.Write([]byte{1})
	if err != nil {
		return err
	}

	conn.SetDeadline(time.Time{})

	finished := make(chan error, 2)

	go func() {
		_, err := io.Copy(input, conn)
		input.Close()
		finished <- err
	}()

	go func() {
		_, err := io.Copy(conn, output)
		finished <- err
	}()

	// The guest can start streaming once the native window exists. Report
	// successful attachment only after the viewer presents the first frame.
	select {
	case err = <-painted:
		if err != nil {
			return err
		}
	case <-time.After(15 * time.Second):
		return errors.New("desktop timed out waiting for the first frame")
	case <-ctx.Done():
		return ctx.Err()
	}

	link.ready <- nil
	err = <-finished
	conn.Close()
	command.Process.Kill()
	<-finished

	return err
}

// Platform libraries may print diagnostics before the first frame.
func viewerReady(status io.Reader) error {
	scanner := bufio.NewScanner(status)

	var detail string

	for scanner.Scan() {
		line := scanner.Text()
		if line == "ready" {
			return nil
		}

		detail = line

		fmt.Fprintln(os.Stderr, line)
	}

	err := scanner.Err()
	if err != nil {
		return err
	}

	if detail == "" {
		detail = "viewer closed before the first frame"
	}

	return fmt.Errorf("desktop startup: %s", detail)
}

func viewDesktop() error {
	return desktop.Run(os.Stdin, os.Stdout, func() error {
		_, err := fmt.Fprintln(os.Stderr, "ready")
		return err
	})
}
