package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

const (
	guestNetworkName = "net0"
	guestNetworkMTU  = sessionwire.NetworkMTU
	guestNetworkFD   = 4 // ExtraFiles after the readiness pipe.
)

type guestNetwork struct {
	tun       *os.File
	transport *os.File
	mutex     sync.Mutex
}

func (network *guestNetwork) writeFrame(packet []byte) error {
	network.mutex.Lock()
	defer network.mutex.Unlock()

	var frame [guestNetworkMTU + 2]byte

	binary.BigEndian.PutUint16(frame[:2], uint16(len(packet)))
	copy(frame[2:], packet)

	network.transport.SetWriteDeadline(time.Now().Add(10 * time.Second))

	_, err := network.transport.Write(frame[:len(packet)+2])
	return err
}

func (network *guestNetwork) readPackets() error {
	var (
		frame [guestNetworkMTU]byte
		size  [2]byte
	)

	for {
		network.transport.SetReadDeadline(time.Now().Add(20 * time.Second))

		_, err := io.ReadFull(network.transport, size[:])
		if err != nil {
			return err
		}

		length := int(binary.BigEndian.Uint16(size[:]))
		if length > len(frame) {
			return errors.New("oversize gateway packet")
		}

		if length == 0 {
			continue
		}

		_, err = io.ReadFull(network.transport, frame[:length])
		if err != nil {
			return err
		}

		_, err = network.tun.Write(frame[:length])
		if err != nil {
			return err
		}
	}
}

func (network *guestNetwork) writePackets() error {
	var packet [guestNetworkMTU + 1]byte

	for {
		count, err := network.tun.Read(packet[:])
		if err != nil {
			return err
		}

		if count > guestNetworkMTU {
			return errors.New("oversize guest packet")
		}

		err = network.writeFrame(packet[:count])
		if err != nil {
			return err
		}
	}
}

func runNetworkHelper(serving bool) error {
	if !serving {
		_, err := startGuestNetwork(sessionwire.Network{Port: sessionwire.NetworkPort, Token: sessionwire.NetworkHandshake}, false)
		return err
	}

	ready := os.NewFile(3, "ready")
	defer ready.Close()

	err := serveGuestNetwork(ready)
	if err != nil {
		fmt.Fprintln(ready, err)
	}

	return err
}

func startGuestNetwork(endpoint sessionwire.Network, private bool) (int, error) {
	if private && endpoint == (sessionwire.Network{}) {
		err := unix.Unshare(unix.CLONE_NEWNET)
		if err != nil {
			return 0, fmt.Errorf("create network namespace: %w", err)
		}

		return 0, exec.Command("ip", "link", "set", "lo", "up").Run()
	}

	// Some kernels only permit virtio-vsock in the initial network namespace.
	// Connect there and pass the socket to the relay that owns the private TUN.
	transport, err := connectGuestVSOCK(endpoint.Port, false)
	if err != nil {
		return 0, fmt.Errorf("connect vsock gateway (requires virtio-vsock): %w", err)
	}

	defer transport.Close()

	transport.SetWriteDeadline(time.Now().Add(10 * time.Second))

	_, err = io.WriteString(transport, endpoint.Token)
	if err != nil {
		return 0, err
	}

	if private {
		err = unix.Unshare(unix.CLONE_NEWNET)
		if err != nil {
			return 0, fmt.Errorf("create network namespace: %w", err)
		}
	}

	return launchGuestService(nil, transport, "--serve-network")
}

func serveGuestNetwork(ready *os.File) error {
	err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		return err
	}

	unix.CloseOnExec(guestNetworkFD)

	err = unix.SetNonblock(guestNetworkFD, true)
	if err != nil {
		return err
	}

	transport := os.NewFile(guestNetworkFD, "gateway-vsock")
	defer transport.Close()

	transport.SetReadDeadline(time.Now().Add(10 * time.Second))

	address, err := sessionwire.ReadNetworkHandshake(transport)
	if err != nil {
		return fmt.Errorf("network gateway handshake: %w", err)
	}

	tun, err := openGuestTUN()
	if err != nil {
		return fmt.Errorf("create %s (requires the tun module and /dev/net/tun): %w", guestNetworkName, err)
	}

	defer tun.Close()

	err = configureGuestNetwork(address)
	if err != nil {
		return err
	}

	network := &guestNetwork{tun: tun, transport: transport}
	results := make(chan error, 2)

	go func() {
		results <- network.writePackets()
	}()

	go func() {
		results <- network.readPackets()
	}()

	_, err = io.WriteString(ready, "ready\n")
	ready.Close()

	if err != nil {
		return err
	}

	// This helper owns one relay. Exit on either pump's failure, even if
	// the other is blocked in the kernel.
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case err = <-results:
			return err
		case <-ticker.C:
			err = network.writeFrame(nil)
			if err != nil {
				return err
			}
		}
	}
}

func connectGuestVSOCK(port uint32, blocking bool) (*os.File, error) {
	err := unix.Access("/sys/module/vmw_vsock_virtio_transport", unix.F_OK)
	if err != nil {
		exec.Command("modprobe", "vmw_vsock_virtio_transport").Run()
	}

	descriptor, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}

	err = unix.Connect(descriptor, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: port})
	if errors.Is(err, unix.EINPROGRESS) {
		poll := []unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLOUT}}

		deadline := time.Now().Add(10 * time.Second)

		for {
			remaining := max(0, time.Until(deadline).Milliseconds())

			_, err = unix.Poll(poll, int(remaining))
			if !errors.Is(err, unix.EINTR) || remaining == 0 {
				break
			}
		}

		if err == nil {
			var status int

			status, err = unix.GetsockoptInt(descriptor, unix.SOL_SOCKET, unix.SO_ERROR)
			if err == nil && status != 0 {
				err = unix.Errno(status)
			}

			if err == nil && poll[0].Revents&unix.POLLOUT == 0 {
				err = errors.New("vsock connect timed out")
			}
		}
	}

	// Keep connect bounded in both modes. os.NewFile checks O_NONBLOCK
	// to decide whether to register the socket with the runtime poller.
	if err == nil && blocking {
		err = unix.SetNonblock(descriptor, false)
	}

	if err != nil {
		unix.Close(descriptor)

		return nil, err
	}

	return os.NewFile(uintptr(descriptor), "gateway-vsock"), nil
}

func openGuestTUN() (*os.File, error) {
	descriptor, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		exec.Command("modprobe", "tun").Run()
		descriptor, err = unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	}

	if err != nil {
		return nil, err
	}

	request, err := unix.NewIfreq(guestNetworkName)
	if err != nil {
		unix.Close(descriptor)

		return nil, err
	}

	request.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)

	err = unix.IoctlIfreq(descriptor, unix.TUNSETIFF, request)
	if err != nil {
		unix.Close(descriptor)

		return nil, err
	}

	// Attach before registering with Go's poller: an unattached TUN reports POLLERR.
	return os.NewFile(uintptr(descriptor), guestNetworkName), nil
}

func configureGuestNetwork(address netip.Addr) error {
	// Configure the static point-to-point link before bringing it up, so Linux
	// does not send router solicitations or duplicate-address detection probes.
	settings := [...]string{"accept_ra", "autoconf", "router_solicitations", "accept_dad"}

	for _, setting := range settings {
		err := os.WriteFile("/proc/sys/net/ipv6/conf/"+guestNetworkName+"/"+setting, []byte("0\n"), 0644)
		if err != nil {
			return fmt.Errorf("disable IPv6 %s on %s: %w", setting, guestNetworkName, err)
		}
	}

	commands := [][]string{
		{"ip", "link", "set", "lo", "up"},
		{"ip", "link", "set", guestNetworkName, "mtu", strconv.Itoa(guestNetworkMTU), "up"},
		{"ip", "addr", "add", sessionwire.NetworkGuest + "/32", "dev", guestNetworkName},
		{"ip", "-6", "addr", "add", address.String() + "/128", "dev", guestNetworkName},
		{"ip", "route", "replace", "default", "dev", guestNetworkName},
		{"ip", "-6", "route", "replace", "default", "dev", guestNetworkName},
	}

	for _, arguments := range commands {
		output, err := exec.Command(arguments[0], arguments[1:]...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("configure guest network (%s): %w: %s", strings.Join(arguments, " "), err, output)
		}
	}

	return nil
}
