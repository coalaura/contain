package main

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/coalaura/contain/internal/vmrpc"
)

func TestReleaseQuarantinesUnconfirmedPorts(t *testing.T) {
	previous := session
	session = &supervisedSession{ctx: context.Background()}

	defer func() {
		session = previous
	}()

	client, server := net.Pipe()
	defer server.Close()

	rpc := vmrpc.New(client)
	defer rpc.Close()

	server.SetDeadline(time.Now().Add(5 * time.Second))
	served := make(chan error, 1)

	go func() {
		served <- replyToRemovals(server)
	}()

	owner := imageSupervisor{rpc: rpc}
	owner.ports[0] = true
	owner.ports[1] = true
	owner.ports[2] = true

	clientSession := imageSession{ports: []int{0, 1, 2}}

	err := owner.release(&clientSession)
	if err == nil {
		t.Fatal("failed removal reported success")
	}

	if owner.ports[0] || !owner.ports[1] || !owner.ports[2] {
		t.Fatalf("only confirmed ports may be recycled: %v", owner.ports[:3])
	}

	err = <-served
	if err != nil {
		t.Fatal(err)
	}
}

func replyToRemovals(connection net.Conn) error {
	for index := range 2 {
		var header [10]byte

		_, err := io.ReadFull(connection, header[:])
		if err != nil {
			return err
		}

		_, err = io.CopyN(io.Discard, connection, int64(binary.BigEndian.Uint32(header[:4])))
		if err != nil {
			return err
		}

		response := vmrpc.Bytes(2, nil)

		if index == 1 {
			response = vmrpc.Bytes(1, vmrpc.Message(vmrpc.Number(1, 13), vmrpc.String(2, "removal not confirmed")))
		}

		binary.BigEndian.PutUint32(header[:4], uint32(len(response)))
		header[8] = 2

		_, err = connection.Write(append(header[:], response...))
		if err != nil {
			return err
		}
	}

	return nil
}
