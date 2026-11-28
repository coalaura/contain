package network

import (
	"io"
	"net"
	"sync"
	"time"
)

type networkRelay struct {
	guest    net.Conn
	host     net.Conn
	timeout  time.Duration
	mutex    sync.Mutex
	activity time.Time
	timer    *time.Timer
	stopped  bool
}

type networkRelayConn struct {
	networkIdleConn
	relay *networkRelay
}

func (relay *networkRelay) touch() {
	relay.mutex.Lock()
	relay.activity = time.Now()
	relay.mutex.Unlock()
}

func (relay *networkRelay) expire() {
	relay.mutex.Lock()

	if relay.stopped {
		relay.mutex.Unlock()

		return
	}

	remaining := time.Until(relay.activity.Add(relay.timeout))
	if remaining > 0 {
		relay.timer.Reset(remaining)
		relay.mutex.Unlock()

		return
	}

	relay.stopped = true
	relay.mutex.Unlock()

	relay.guest.Close()
	relay.host.Close()
}

func (relay *networkRelay) stop() {
	relay.mutex.Lock()
	relay.stopped = true
	relay.timer.Stop()
	relay.mutex.Unlock()
}

func (connection *networkRelayConn) Read(data []byte) (int, error) {
	count, err := connection.networkIdleConn.Read(data)
	if count > 0 {
		connection.relay.touch()
	}

	return count, err
}

func (connection *networkRelayConn) Write(data []byte) (int, error) {
	count, err := connection.networkIdleConn.Write(data)
	if count > 0 {
		connection.relay.touch()
	}

	return count, err
}

func relayNetwork(guest, host net.Conn, timeout time.Duration) {
	finished := make(chan struct{})
	relay := &networkRelay{guest: guest, host: host, timeout: timeout, activity: time.Now()}

	// Either direction keeps the relay alive. Check shared activity only on expiry, not with a timer reset for every chunk.
	relay.timer = time.AfterFunc(timeout, relay.expire)
	defer relay.stop()

	guest.SetReadDeadline(time.Time{})
	host.SetReadDeadline(time.Time{})

	guestIdle := &networkRelayConn{Conn: guest, writeTimeout: timeout, relay: relay}
	hostIdle := &networkRelayConn{Conn: host, writeTimeout: timeout, relay: relay}

	go func() {
		defer close(finished)

		var data [networkBuffer]byte

		_, err := io.CopyBuffer(hostIdle, guestIdle, data[:])
		finishNetworkWrite(host, guest, err)
	}()

	var data [networkBuffer]byte

	_, err := io.CopyBuffer(guestIdle, hostIdle, data[:])
	finishNetworkWrite(guest, host, err)

	<-finished
}

func finishNetworkWrite(destination, source net.Conn, err error) {
	if writer, ok := destination.(networkCloseWriter); ok && err == nil {
		writer.CloseWrite()

		return
	}

	destination.Close()
	source.Close()
}
