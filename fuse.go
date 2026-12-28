package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/openvmm"
	"github.com/coalaura/contain/internal/sessionwire"
)

const fuseTokenSize = 16

type fuseServer struct {
	listener     *net.UnixListener
	disconnected chan<- string
	mutex        sync.Mutex
	exports      map[string]*fuseExport
	pending      map[*net.UnixConn]struct{}
	closed       bool
	workers      sync.WaitGroup
}

type fuseExport struct {
	path      string
	guestPath string
	readonly  bool
	socket    *os.File
	done      chan struct{}
}

var errFuseShutdown = errors.New("FUSE worker shutdown could not be confirmed; session resources retained")

func (server *fuseServer) attach(mounts []mount.Mount) ([]sessionwire.Mount, error) {
	server.mutex.Lock()
	defer server.mutex.Unlock()

	if server.closed {
		return nil, net.ErrClosed
	}

	if len(mounts) > sessionwire.SessionPorts-len(server.exports) {
		return nil, fmt.Errorf("too many FUSE shares (maximum %d per VM)", sessionwire.SessionPorts)
	}

	shares := guestShares(mounts)

	var secret [fuseTokenSize]byte

	for index := range mounts {
		share := &mounts[index]

		rand.Read(secret[:])
		token := hex.EncodeToString(secret[:])

		server.exports[token] = &fuseExport{path: share.HostPath, guestPath: share.GuestPath, readonly: share.Readonly}
		shares[index].FuseToken = token
	}

	return shares, nil
}

func (server *fuseServer) accept() {
	defer server.workers.Done()

	for {
		conn, err := server.listener.AcceptUnix()
		if err != nil {
			return
		}

		// Half-open handshakes must not consume active share slots.
		server.mutex.Lock()

		if server.closed || len(server.pending) >= sessionwire.SessionPorts {
			server.mutex.Unlock()

			conn.Close()

			continue
		}

		server.pending[conn] = struct{}{}
		server.mutex.Unlock()

		server.workers.Go(func() {
			server.serve(conn)
		})
	}
}

func (server *fuseServer) serve(conn *net.UnixConn) {
	defer conn.Close()

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	var token [2 * fuseTokenSize]byte

	_, err := io.ReadFull(conn, token[:])

	server.mutex.Lock()
	delete(server.pending, conn)

	// Only the host chooses the directory and access mode. Keep a claimed
	// token reserved until teardown, even if its stream disconnects early.
	export := server.exports[string(token[:])]
	if err != nil || server.closed || export == nil || export.socket != nil {
		server.mutex.Unlock()

		return
	}

	// Disassociate the socket from the runtime poller before native blocking I/O.
	file, err := conn.File()
	if err != nil {
		server.mutex.Unlock()

		return
	}

	socket := file.Fd()
	export.socket = file
	export.done = make(chan struct{})

	server.mutex.Unlock()

	defer close(export.done)
	defer file.Close()

	openvmm.ServeFuse(socket, export.path, export.readonly)

	// Temporary VMs have no session PID 1 to reap and monitor the relay.
	select {
	case server.disconnected <- export.guestPath:
	default:
	}
}

func (server *fuseServer) release(shares []sessionwire.Mount) error {
	if len(shares) == 0 {
		return nil
	}

	active := make([]*fuseExport, 0, len(shares))

	server.mutex.Lock()

	if server.closed {
		server.mutex.Unlock()

		return net.ErrClosed
	}

	for index := range shares {
		token := shares[index].FuseToken

		export := server.exports[token]
		if export == nil || export.socket == nil {
			delete(server.exports, token)

			continue
		}

		active = append(active, export)
	}

	server.mutex.Unlock()

	// Keep slots and host temporary storage quarantined if a native filesystem
	// operation outlives cancellation. Other sessions can continue independently.
	timer := time.NewTimer(shutdownGrace)
	defer timer.Stop()

	for _, export := range active {
		select {
		case <-export.done:
		default:
			go export.stop()
		}
	}

	for _, export := range active {
		select {
		case <-export.done:
		case <-timer.C:
			return errors.New("FUSE worker shutdown timed out; shares quarantined until VM shutdown")
		}
	}

	server.mutex.Lock()

	for index := range shares {
		delete(server.exports, shares[index].FuseToken)
	}

	server.mutex.Unlock()

	return nil
}

func (server *fuseServer) close() error {
	// Take ownership before interrupting native I/O. A late session release
	// must leave temporary storage to the VM until all workers have stopped.
	server.mutex.Lock()
	server.closed = true

	pending := server.pending
	exports := server.exports

	server.pending = nil
	server.exports = nil
	server.mutex.Unlock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		server.listener.Close()

		for conn := range pending {
			conn.Close()
		}

		for _, export := range exports {
			if export.socket != nil {
				export.stop()
			}
		}

		server.workers.Wait()
	}()

	select {
	case <-done:
		return nil
	case <-time.After(shutdownGrace):
		return errFuseShutdown
	}
}

func (export *fuseExport) stop() {
	raw, err := export.socket.SyscallConn()
	if err == nil {
		raw.Control(stopFuseSocket)
	}
}

func startFuseServer(path string, disconnected chan<- string) (*fuseServer, error) {
	address := &net.UnixAddr{Name: path, Net: "unix"}

	listener, err := net.ListenUnix("unix", address)
	if err != nil {
		return nil, err
	}

	server := &fuseServer{
		listener:     listener,
		disconnected: disconnected,
		exports:      make(map[string]*fuseExport, sessionwire.SessionPorts),
		pending:      make(map[*net.UnixConn]struct{}, sessionwire.SessionPorts),
	}

	server.workers.Add(1)
	go server.accept()

	return server, nil
}
