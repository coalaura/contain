package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/coalaura/contain/internal/sessionwire"
)

func startSessionBroker(ctx context.Context, con *console, address string) (*console, error) {
	err := con.runShell(ctx, "mkdir -p /root/.config /root/.local && modprobe virtiofs && /run/contain-resize --sessions")
	if err != nil {
		return nil, fmt.Errorf("start guest session broker: %w", err)
	}

	control, err := ConnectConsole(ctx, address, io.Discard)
	if err != nil {
		return nil, fmt.Errorf("connect to guest session broker: %w", err)
	}

	// Only take over the boot console once startup cleanup no longer needs it.
	go io.Copy(io.Discard, con.Reader())

	return control, nil
}

func runSharedGuest(ctx context.Context, control *console, exited <-chan struct{}, processErr *error) error {
	transportFailed := make(chan error, 1)

	imageOwner.guest = sessionwire.NewTransport(deadlineWriter{conn: control.conn}, func(failure error) {
		transportFailed <- failure
		control.Close()
		session.requestShutdown()
	})

	defer imageOwner.guest.Close(errors.New("shared session transport closed"))

	guestDone := make(chan error, 1)

	go func() {
		guestDone <- imageOwner.serveGuest(control.Reader())
	}()

	var err error

	select {
	case <-session.requested:
	case <-exited:
	case <-ctx.Done():
	case err = <-guestDone:
		session.requestShutdown()
	case err = <-transportFailed:
		session.requestShutdown()
	}

	// The host shutdown controller owns escalation from the original request.
	select {
	case <-exited:
		return errors.Join(err, *processErr)
	case <-session.ctx.Done():
		return errors.Join(err, session.ctx.Err())
	}
}
