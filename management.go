package main

import (
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/sessionwire"
)

// Only these fields cross the inspection socket. Join requests and machine
// configuration also contain commands, credentials and private mount details.
type vmStatus struct {
	ID         string
	Started    time.Time
	Filesystem string
	Temporary  bool
	Stopping   bool
	Sessions   []sessionStatus
}

type sessionStatus struct {
	ID        string
	Started   time.Time
	Workspace string
	Ports     []string
	Ready     bool
	Stopping  bool
}

func (owner *imageSupervisor) manage(listener net.Listener, done chan<- struct{}) {
	defer close(done)

	slots := make(chan struct{}, 32)

	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}

		select {
		case slots <- struct{}{}:
			owner.handlers.Go(func() {
				defer conn.Close()

				owner.handleManagement(conn)
				<-slots
			})
		default:
			conn.Close()
		}
	}
}

func (owner *imageSupervisor) handleManagement(conn net.Conn) {
	conn.SetReadDeadline(time.Now().Add(time.Second))

	request, err := sessionwire.Read(conn)
	if err != nil {
		return
	}

	response := sessionwire.Frame{Kind: request.Kind}

	switch request.Kind {
	case "gui":
		err = owner.openDesktop(request.ID, string(request.Data))
	case "status":
		response.Data, err = json.Marshal(owner.status())
	case "stop", "stop-vm":
		// Pin the request to the VM observed during discovery, even if a
		// replacement supervisor has already reused this image's socket.
		if request.ID != owner.vm.ID {
			err = errors.New("image VM has changed")
		} else if (request.Kind == "stop") != (len(request.Data) > 0) {
			err = errors.New("invalid stop target")
		} else {
			err = owner.stop(string(request.Data))
		}
	default:
		return
	}

	if err != nil {
		response = sessionwire.Frame{Kind: "error", Error: err.Error()}
	}

	writer := sessionwire.Writer{Output: deadlineWriter{conn: conn}}
	writer.Write(response)
}

func (owner *imageSupervisor) status() vmStatus {
	owner.mutex.Lock()
	defer owner.mutex.Unlock()

	status := owner.vm
	status.Stopping = owner.closing || channelClosed(session.requested)

	if status.Temporary {
		info := status.Sessions[0]
		info.Ready = session.started.Load()
		status.Sessions = []sessionStatus{info}

		return status
	}

	status.Sessions = make([]sessionStatus, 0, len(owner.sessions))

	for _, client := range owner.sessions {
		info := client.info
		info.Stopping = channelClosed(client.stop)

		status.Sessions = append(status.Sessions, info)
	}

	return status
}

func (owner *imageSupervisor) stop(identifier string) error {
	owner.mutex.Lock()

	waitVM := identifier == "" || owner.vm.Temporary && identifier == owner.vm.ID
	if waitVM {
		owner.closing = true
	}

	targets := make([]*imageSession, 0, len(owner.sessions))

	for id, client := range owner.sessions {
		if waitVM || id == identifier {
			client.close(true)
			targets = append(targets, client)
		}
	}

	empty := owner.count == 0
	owner.mutex.Unlock()

	if !waitVM && len(targets) == 0 {
		return errors.New("session has already ended")
	}

	if empty {
		session.requestShutdown()
	}

	deadline := time.NewTimer(frontendShutdownGrace)
	defer deadline.Stop()

	var result error

	for _, client := range targets {
		select {
		case <-client.done:
			waitVM = waitVM || client.last

			if client.cleanupFailed {
				result = errors.New("session cleanup failed; check the session and VM logs")
			}
		case <-deadline.C:
			return errors.New("session cleanup timed out")
		}
	}

	if waitVM {
		select {
		case <-owner.stopped:
			if owner.result != nil {
				return errors.New("VM shutdown failed; check the VM logs")
			}
		case <-deadline.C:
			return errors.New("VM shutdown timed out")
		}
	}

	return result
}

func describeSession(identifier string, mounts []mount.Mount, ports []string) sessionStatus {
	info := sessionStatus{ID: identifier, Started: time.Now(), Ports: ports, Workspace: "-"}

	if len(mounts) > 0 {
		info.Workspace = mounts[0].HostPath
	}

	return info
}
