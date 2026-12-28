package main

import (
	"bufio"
	"context"
	"errors"
	"net"

	"github.com/coalaura/contain/internal/sessionwire"
)

func runSharedGuest(ctx context.Context, control net.Conn, exited <-chan struct{}, processErr *error) error {
	transportFailed := make(chan error, 1)

	imageOwner.guest = sessionwire.NewTransport(deadlineWriter{conn: control}, func(failure error) {
		transportFailed <- failure
		control.Close()
		session.requestShutdown()
	})

	defer imageOwner.guest.Close(errors.New("shared session transport closed"))

	guestDone := make(chan error, 1)

	go func() {
		guestDone <- imageOwner.serveGuest(bufio.NewReader(control))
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
