package main

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
)

func runSharedGuest(ctx context.Context, con *console, address string, networkDone, exited <-chan struct{}, processErr *error) error {
	err := con.runShell(ctx, "mkdir -p /workspace /projects /root/.config /root/.local && modprobe virtiofs && /run/contain-resize --sessions")
	if err != nil {
		return err
	}

	control, err := ConnectConsole(ctx, address, io.Discard)
	if err != nil {
		return err
	}

	defer control.Close()

	imageOwner.guest = &sessionwire.Writer{Output: deadlineWriter{conn: control.conn}}

	guestDone := make(chan error, 1)

	go func() {
		guestDone <- imageOwner.serveGuest(control.Reader())
	}()

	select {
	case <-session.requested:
	case <-exited:
	case <-ctx.Done():
	case <-networkDone:
		err = errors.New("VM-wide network gateway disconnected")
		session.requestShutdown()
	case err = <-guestDone:
		session.requestShutdown()
	}

	select {
	case <-exited:
		return errors.Join(err, *processErr)
	case <-time.After(hostShutdownGrace + processShutdownGrace):
		return errors.Join(err, errors.New("image VM shutdown exceeded deadline"))
	case <-session.ctx.Done():
		return errors.Join(err, session.ctx.Err())
	}
}
