package network

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"
)

func TestGuestIPv6Packet(t *testing.T) {
	source := netip.MustParseAddr("fd51:2222:3333::2")
	destination := netip.MustParseAddr("2001:db8::1")
	policy := networkPolicy{mode: "open", guestAddress6: source, allowLoopback: true, allowLAN: true}

	// A full-size ICMPv6 echo request, including the IPv6 pseudo-header checksum.
	packet := make([]byte, 1500)
	packet[0] = 0x60
	packet[6] = 58
	packet[7] = 64
	copy(packet[8:24], source.AsSlice())
	copy(packet[24:40], destination.AsSlice())

	payload := packet[40:]
	payload[0] = 128
	binary.BigEndian.PutUint16(packet[4:6], uint16(len(payload)))
	sum := networkPseudoSum(source, destination, 58, len(payload))
	binary.BigEndian.PutUint16(payload[2:4], networkChecksum(payload, sum))

	_, err := policy.inspectNetworkPacket(packet)
	if err != nil {
		t.Fatal(err)
	}

	_, err = policy.inspectNetworkPacket(append(packet, 0))
	if !errors.Is(err, networkPacketError("packet exceeds MTU")) {
		t.Fatalf("oversize packet: %v", err)
	}

	policy.guestAddress6 = netip.MustParseAddr("fd51:2222:3334::2")

	_, err = policy.inspectNetworkPacket(packet)
	if !errors.Is(err, networkPacketError("unexpected source address")) {
		t.Fatalf("packet from another VM: %v", err)
	}
}

func TestGuestNetworkReservations(t *testing.T) {
	policy := networkPolicy{mode: "open", guestAddress6: netip.MustParseAddr("fd51:2222:3333::2"), allowLoopback: true, allowLAN: true}
	reserved := [...]netip.Addr{dnsAddress, guestAddress4, publishAddress, policy.guestAddress6}

	for _, address := range reserved {
		err := policy.checkDestination(address)
		if !errors.Is(err, errNetworkDenied) {
			t.Fatalf("forwarding to %s: %v", address, err)
		}
	}

	err := policy.checkDestination(netip.MustParseAddr("10.128.0.4"))
	if err != nil {
		t.Fatal(err)
	}

	internal := [...]netip.Addr{dnsAddress, publishAddress}

	for _, address := range internal {
		policy.mode = "isolated"
		packet := guestUDPRequest(address, 53)

		_, err = policy.inspectNetworkPacket(packet)
		if err != nil {
			t.Fatalf("internal packet to %s: %v", address, err)
		}

		err = policy.checkForward(netip.AddrPortFrom(address, 53), true)
		if !errors.Is(err, errNetworkDenied) {
			t.Fatalf("forwarded internal packet to %s: %v", address, err)
		}

		policy.mode = "closed"

		_, err = policy.inspectNetworkPacket(packet)
		if !errors.Is(err, denyClosed) {
			t.Fatalf("closed network packet to %s: %v", address, err)
		}

	}
}

func guestUDPRequest(destination netip.Addr, port uint16) []byte {
	packet := make([]byte, 28)
	packet[0] = 0x45
	packet[8] = 64
	packet[9] = 17
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	copy(packet[12:16], guestAddress4.AsSlice())
	copy(packet[16:20], destination.AsSlice())
	binary.BigEndian.PutUint16(packet[10:12], networkChecksum(packet[:20], 0))
	binary.BigEndian.PutUint16(packet[20:22], 49152)
	binary.BigEndian.PutUint16(packet[22:24], port)
	binary.BigEndian.PutUint16(packet[24:26], 8)

	return packet
}
