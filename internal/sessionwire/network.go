package sessionwire

import (
	"errors"
	"io"
	"net/netip"
)

const (
	NetworkMTU       = 1500
	NetworkDNS       = "10.128.0.1"
	NetworkGuest     = "10.128.0.2"
	NetworkPublisher = "10.128.0.3"
	NetworkHandshake = "GATEWAY2"
)

// The gateway sends the VM's IPv6 address before the first length-prefixed packet.
func SendNetworkHandshake(writer io.Writer, address netip.Addr) error {
	var reply [len(NetworkHandshake) + 16]byte

	copy(reply[:], NetworkHandshake)
	copy(reply[len(NetworkHandshake):], address.AsSlice())

	return writeFull(writer, reply[:])
}

func ReadNetworkHandshake(reader io.Reader) (netip.Addr, error) {
	var reply [len(NetworkHandshake) + 16]byte

	_, err := io.ReadFull(reader, reply[:])
	if err != nil {
		return netip.Addr{}, err
	}

	if string(reply[:len(NetworkHandshake)]) != NetworkHandshake || reply[len(NetworkHandshake)] != 0xfd {
		return netip.Addr{}, errors.New("invalid network gateway handshake")
	}

	return netip.AddrFrom16([16]byte(reply[len(NetworkHandshake):])), nil
}
