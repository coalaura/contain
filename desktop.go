package main

import (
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
	busy atomic.Bool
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
	if !slot.busy.CompareAndSwap(false, true) {
		return nil, errors.New("desktop viewer already active")
	}

	endpoint := service.ReserveStream()

	listener, err := listenGuest(service.PortPath(endpoint.Port))
	if err != nil {
		slot.busy.Store(false)

		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	link := &desktopLink{endpoint: endpoint, ready: make(chan error, 1), cancel: cancel}

	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()

	go func() {
		defer slot.busy.Store(false)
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

func (link *desktopLink) serve(ctx context.Context, listener *net.UnixListener) error {
	deadline := time.Now().Add(45 * time.Second)
	listener.SetDeadline(deadline)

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

		listener.Close()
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

		if need[0] == 1 {
			err = sessionwire.SendBootstrap(conn, func(w io.Writer) error {
				_, err := io.Copy(w, bytes.NewReader(desktopRuntime))
				return err
			})

			if err != nil {
				return fmt.Errorf("transfer desktop: %w", err)
			}
		} else if need[0] != 0 {
			return errors.New("invalid desktop handshake")
		}

		conn.SetDeadline(time.Now().Add(25 * time.Second))

		response, err := sessionwire.Read(conn)
		if err != nil {
			return err
		}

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
	command.Stderr = os.Stderr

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

	link.ready <- nil

	finished := make(chan struct{}, 2)

	go func() {
		io.Copy(input, conn)
		finished <- struct{}{}
	}()

	go func() {
		io.Copy(conn, output)
		finished <- struct{}{}
	}()

	<-finished
	conn.Close()
	command.Process.Kill()
	<-finished

	return nil
}

func viewDesktop() error {
	return desktop.Run(os.Stdin, os.Stdout)
}
