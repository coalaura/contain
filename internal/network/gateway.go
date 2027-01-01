package network

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

const (
	networkConnections      = 128
	networkBuffer           = 64 * 1024
	networkIdle             = 2 * time.Minute
	networkDialTimeout      = 10 * time.Second
	networkHeartbeatTimeout = 20 * time.Second
	ShutdownTimeout         = 5 * time.Second
)

type Service struct {
	directory     string
	guestAddress6 netip.Addr
	config        Config
	dns           DNSConfig
	ca            *Authority
	credentials   *Credentials
	logger        *networkLogger
	mutex         sync.Mutex
	nextPort      uint32
	gateways      map[*Gateway]struct{}
}

type Gateway struct {
	service      *Service
	sessionID    string
	ctx          context.Context
	cancel       context.CancelFunc
	policy       *networkPolicy
	oauthBackoff oauthBackoff
	dnsQueries   map[string]*dnsQueryFlight
	dnsRequests  chan struct{}
	dnsBuffers   chan []byte
	dnsTransport *http.Transport
	endpoint     sessionwire.Network
	listener     net.Listener
	published    []io.Closer
	stack        *stack.Stack
	link         *channel.Endpoint
	ready        chan struct{}
	done         chan struct{}
	stopped      chan struct{}
	flows        chan struct{}
	sockets      chan struct{}
	requests     chan struct{}
	workers      sync.WaitGroup
	mutex        sync.Mutex
	writeMutex   sync.Mutex
	writeBuffer  [networkMTU + 2]byte
	connections  map[net.Conn]struct{}
	transport    net.Conn
	transportEnd atomic.Pointer[networkEvent]
}

// Deadline refreshes bound idle connections without imposing a total streaming lifetime.
type networkIdleConn struct {
	net.Conn
	readTimeout   time.Duration
	writeTimeout  time.Duration
	deadlineMutex sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
}

type networkSocketConn struct {
	net.Conn
	slots          chan struct{}
	once           sync.Once
	datagramPolicy *networkPolicy
	destination    netip.Addr
}

type networkCloseWriter interface {
	CloseWrite() error
}

func (connection *networkSocketConn) Close() error {
	err := connection.Conn.Close()

	connection.once.Do(func() {
		<-connection.slots
	})

	return err
}

func (connection *networkSocketConn) CloseWrite() error {
	if writer, ok := connection.Conn.(networkCloseWriter); ok {
		return writer.CloseWrite()
	}

	return connection.Close()
}

func (connection *networkSocketConn) Write(data []byte) (int, error) {
	if connection.datagramPolicy != nil {
		// UDP can be rerouted between datagrams. Refresh host interfaces here rather
		// than caching them across sends, even though this costs interface-query allocations.
		err := connection.datagramPolicy.checkDestination(connection.destination)
		if err != nil {
			return 0, err
		}
	}

	return connection.Conn.Write(data)
}

func (connection *networkIdleConn) SetDeadline(deadline time.Time) error {
	connection.deadlineMutex.Lock()
	defer connection.deadlineMutex.Unlock()

	connection.readDeadline = deadline
	connection.writeDeadline = deadline

	return connection.Conn.SetDeadline(deadline)
}

func (connection *networkIdleConn) SetReadDeadline(deadline time.Time) error {
	connection.deadlineMutex.Lock()
	defer connection.deadlineMutex.Unlock()

	connection.readDeadline = deadline

	return connection.Conn.SetReadDeadline(deadline)
}

func (connection *networkIdleConn) SetWriteDeadline(deadline time.Time) error {
	connection.deadlineMutex.Lock()
	defer connection.deadlineMutex.Unlock()

	connection.writeDeadline = deadline

	return connection.Conn.SetWriteDeadline(deadline)
}

func (connection *networkIdleConn) Read(data []byte) (int, error) {
	if connection.readTimeout == 0 {
		return connection.Conn.Read(data)
	}

	connection.deadlineMutex.Lock()
	deadline := networkDeadline(connection.readDeadline, connection.readTimeout)
	connection.Conn.SetReadDeadline(deadline)
	connection.deadlineMutex.Unlock()

	return connection.Conn.Read(data)
}

func (connection *networkIdleConn) Write(data []byte) (int, error) {
	if connection.writeTimeout == 0 {
		return connection.Conn.Write(data)
	}

	connection.deadlineMutex.Lock()
	deadline := networkDeadline(connection.writeDeadline, connection.writeTimeout)
	connection.Conn.SetWriteDeadline(deadline)
	connection.deadlineMutex.Unlock()

	return connection.Conn.Write(data)
}

func (service *Service) SocketDirectory() string {
	return service.directory
}

func (service *Service) Path() string {
	return filepath.Join(service.directory, "v")
}

// ReserveStream shares the gateway's monotonically increasing port space.
// It does not create an IP gateway, even in closed network mode.
func (service *Service) ReserveStream() sessionwire.Network {
	service.mutex.Lock()
	defer service.mutex.Unlock()

	service.nextPort++

	return sessionwire.Network{Port: service.nextPort, Token: rand.Text()}
}

func (service *Service) PortPath(port uint32) string {
	return service.Path() + "_" + strconv.FormatUint(uint64(port), 10)
}

func (service *Service) Close() error {
	// All VM sockets share this directory until VM cleanup.
	return errors.Join(service.Shutdown(), os.RemoveAll(service.directory))
}

func (service *Service) Shutdown() error {
	// Take ownership once. Close also handles startup failures, but must
	// never restart a drain that already timed out at VM exit.
	service.mutex.Lock()
	pending := service.gateways
	service.gateways = nil
	service.mutex.Unlock()

	if len(pending) == 0 {
		return nil
	}

	// All gateways drain concurrently against a single VM-wide deadline.
	deadline := time.After(ShutdownTimeout)

	for gateway := range pending {
		gateway.cancel()
	}

	for gateway := range pending {
		err := gateway.wait(deadline)
		if err != nil {
			return err
		}
	}

	return nil
}

func (service *Service) StartSession(ctx context.Context, sessionID string, ports []string) (*Gateway, error) {
	return service.start(ctx, sessionID, ports, sessionwire.Network{})
}

func (service *Service) StartTemporary(ctx context.Context, sessionID string) (*Gateway, error) {
	return service.start(ctx, sessionID, service.config.Ports, sessionwire.Network{Port: sessionwire.NetworkPort, Token: sessionwire.NetworkHandshake})
}

func (gateway *Gateway) Endpoint() sessionwire.Network {
	if gateway == nil {
		return sessionwire.Network{}
	}

	return gateway.endpoint
}

func (gateway *Gateway) Done() <-chan struct{} {
	if gateway == nil {
		return nil
	}

	return gateway.done
}

func (gateway *Gateway) Close() error {
	if gateway == nil {
		return nil
	}

	gateway.cancel()

	return gateway.wait(time.After(ShutdownTimeout))
}

func (gateway *Gateway) wait(deadline <-chan time.Time) error {
	select {
	case <-gateway.stopped:
		return nil
	case <-deadline:
		// A later VM shutdown cannot make this session's workers stop faster.
		gateway.unregister()

		return fmt.Errorf("network gateway shutdown timed out for session %s", gateway.sessionID)
	}
}

func (gateway *Gateway) shutdown() {
	// Cancellation prevents new admissions. Detach the sockets before closing
	// them so workers can finish without contending with a blocking Close.
	gateway.mutex.Lock()
	connections := gateway.connections
	gateway.connections = nil
	gateway.mutex.Unlock()

	gateway.listener.Close()

	for _, listener := range gateway.published {
		listener.Close()
	}

	for connection := range connections {
		connection.Close()
	}

	gateway.dnsTransport.CloseIdleConnections()

	gateway.stack.Close()
	gateway.workers.Wait()
	gateway.stack.Wait()
	gateway.link.Close()

	gateway.record(networkEvent{protocol: "GATEWAY", action: "STOP"})
	gateway.service.logger.flush()
	gateway.unregister()
	close(gateway.stopped)
}

func (gateway *Gateway) unregister() {
	gateway.service.mutex.Lock()
	delete(gateway.service.gateways, gateway)
	gateway.service.mutex.Unlock()
}

func (gateway *Gateway) track(connection net.Conn) bool {
	gateway.mutex.Lock()

	if gateway.ctx.Err() != nil {
		gateway.mutex.Unlock()

		connection.Close()

		return false
	}

	gateway.connections[connection] = struct{}{}
	gateway.mutex.Unlock()

	return true
}

func (gateway *Gateway) release(connection net.Conn) {
	// gonet.Close leaves its deadline timers running until the idle timeout.
	switch connection.(type) {
	case *gonet.TCPConn, *gonet.UDPConn:
		connection.SetDeadline(time.Time{})
	}

	connection.Close()

	gateway.mutex.Lock()
	delete(gateway.connections, connection)
	gateway.mutex.Unlock()
}

func (gateway *Gateway) launch(work func()) bool {
	gateway.mutex.Lock()
	defer gateway.mutex.Unlock()

	if gateway.ctx.Err() != nil {
		return false
	}

	select {
	case gateway.flows <- struct{}{}:
	default:
		return false
	}

	gateway.workers.Go(func() {
		defer func() {
			<-gateway.flows
		}()

		work()
	})

	return true
}

func (gateway *Gateway) dial(ctx context.Context, protocol string, destination netip.AddrPort) (net.Conn, error) {
	connection, err := gateway.connect(ctx, protocol, destination)

	label := "TCP"

	if protocol == "udp" {
		label = "UDP"
	}

	gateway.logConnection(label, destination, err)

	return connection, err
}

func (gateway *Gateway) connect(ctx context.Context, protocol string, destination netip.AddrPort) (net.Conn, error) {
	if gateway.ctx.Err() != nil {
		return nil, context.Canceled
	}

	if destination.Port() == 0 {
		return nil, denyDestination
	}

	if protocol == "udp" && destination.Port() == 443 && gateway.policy.mode != "open" {
		return nil, denyUDP443
	}

	if protocol != "tcp" && protocol != "udp" {
		return nil, errNetworkPacket
	}

	err := gateway.policy.checkDestination(destination.Addr())
	if err != nil {
		return nil, err
	}

	select {
	case gateway.sockets <- struct{}{}:
	default:
		return nil, errSocketLimit
	}

	// Only numeric, validated addresses reach DialContext: no proxy or DNS redirection.
	dialer := net.Dialer{Timeout: networkDialTimeout, KeepAlive: 30 * time.Second}

	connection, err := dialer.DialContext(ctx, protocol, destination.String())
	if err != nil {
		<-gateway.sockets

		return nil, err
	}

	counted := &networkSocketConn{Conn: connection, slots: gateway.sockets}

	if protocol == "udp" {
		counted.datagramPolicy = gateway.policy
		counted.destination = destination.Addr()
	}

	if !gateway.track(counted) {
		return nil, context.Canceled
	}

	return counted, nil
}

func (gateway *Gateway) forwardTCP(request *tcp.ForwarderRequest) {
	destination := networkEndpointDestination(request.ID())
	if gateway.policy.servesDNS(destination) {
		gateway.forwardDNSTCP(request)

		return
	}

	err := gateway.policy.checkForward(destination, false)
	if err != nil {
		gateway.logConnection("TCP", destination, err)

		request.Complete(true)

		return
	}

	started := gateway.launch(func() {
		// Do not acknowledge guest TCP until the original destination is reachable.
		// Otherwise Happy Eyeballs selects an unusable address family, especially for TLS.
		host, err := gateway.dial(gateway.ctx, "tcp", destination)
		if err != nil {
			request.Complete(true)

			return
		}

		var queue waiter.Queue

		endpoint, endpointErr := request.CreateEndpoint(&queue)
		request.Complete(endpointErr != nil)

		if endpointErr != nil {
			gateway.release(host)

			return
		}

		defer gateway.retireTCP(endpoint)
		defer gateway.release(host)

		guest := gonet.NewTCPConn(&queue, endpoint)
		if !gateway.track(guest) {
			return
		}

		defer gateway.release(guest)

		if destination.Port() == 443 && gateway.policy.inspectHTTPS {
			gateway.routeHTTPS(guest, host, destination)

			return
		}

		relayNetwork(guest, host, networkIdle)
	})

	if !started {
		gateway.record(networkEvent{protocol: "TCP", action: "DROP", destination: destination, reason: "flow limit or shutdown"})

		request.Complete(true)
	}
}

func (gateway *Gateway) retireTCP(endpoint tcpip.Endpoint) {
	state := tcp.EndpointState(endpoint.State())
	if state == tcp.StateClose || state == tcp.StateError {
		return
	}

	// Keep closing and TIME_WAIT endpoints inside the flow budget, including queued data.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	timer := time.NewTimer(networkIdle)
	defer timer.Stop()

	for {
		select {
		case <-ticker.C:
			state = tcp.EndpointState(endpoint.State())
			if state == tcp.StateClose || state == tcp.StateError {
				return
			}

		case <-timer.C:
			endpoint.Abort()

			return
		case <-gateway.ctx.Done():
			endpoint.Abort()

			return
		}
	}
}

func (gateway *Gateway) forwardUDP(request *udp.ForwarderRequest) bool {
	destination := networkEndpointDestination(request.ID())

	err := gateway.policy.checkForward(destination, true)
	if err != nil {
		gateway.logConnection("UDP", destination, err)

		return false
	}

	// Create synchronously to register the tuple before another datagram arrives.
	var queue waiter.Queue

	endpoint, endpointErr := request.CreateEndpoint(&queue)
	if endpointErr != nil {
		return true
	}

	guest := gonet.NewUDPConn(&queue, endpoint)

	started := gateway.launch(func() {
		if !gateway.track(guest) {
			return
		}

		defer gateway.release(guest)

		host, err := gateway.dial(gateway.ctx, "udp", destination)
		if err != nil {
			return
		}

		defer gateway.release(host)
		relayNetworkDatagrams(guest, host)
	})

	if !started {
		gateway.record(networkEvent{protocol: "UDP", action: "DROP", destination: destination, reason: "flow limit or shutdown"})

		guest.Close()
	}

	return true
}

func (gateway *Gateway) accept() (net.Conn, error) {
	defer gateway.listener.Close()

	token := make([]byte, len(gateway.endpoint.Token))

	for {
		connection, err := gateway.listener.Accept()
		if err != nil {
			return nil, err
		}

		if !gateway.track(connection) {
			return nil, net.ErrClosed
		}

		connection.SetDeadline(time.Now().Add(networkDialTimeout))

		_, err = io.ReadFull(connection, token)
		if err == nil && string(token) == gateway.endpoint.Token {
			return connection, nil
		}

		gateway.release(connection)
	}
}

func (gateway *Gateway) serve() {
	defer gateway.workers.Done()
	defer close(gateway.done)
	defer gateway.cancel()

	connection, err := gateway.accept()
	if err != nil {
		gateway.logTransportEnd("accept", err)

		return
	}

	defer gateway.release(connection)

	gateway.transport = connection

	err = sessionwire.SendNetworkHandshake(connection, gateway.policy.guestAddress6)
	if err != nil {
		gateway.logTransportEnd("handshake_write", err)

		return
	}

	connection.SetDeadline(time.Time{})

	close(gateway.ready)

	gateway.record(networkEvent{protocol: "GATEWAY", action: "READY"})

	gateway.workers.Add(1)
	go gateway.writePackets()

	var (
		frame [networkMTU]byte
		size  [2]byte
	)

	for {
		connection.SetReadDeadline(time.Now().Add(networkHeartbeatTimeout))

		_, err = io.ReadFull(connection, size[:])
		if err != nil {
			gateway.logTransportEnd("frame_header", err)

			return
		}

		length := int(binary.BigEndian.Uint16(size[:]))
		if length > len(frame) {
			gateway.logTransportEnd("frame_header", errors.New("oversize guest packet"))

			return
		}

		if length == 0 {
			err = gateway.writeFrame(nil)
			if err != nil {
				gateway.logTransportEnd("heartbeat_write", err)

				return
			}

			continue
		}

		_, err = io.ReadFull(connection, frame[:length])
		if err != nil {
			gateway.logTransportEnd("frame_payload", err)

			return
		}

		parsed, packetErr := gateway.policy.inspectNetworkPacket(frame[:length])
		if packetErr != nil {
			gateway.logPacketDrop(parsed, packetErr)

			continue
		}

		if parsed.protocol == 1 || parsed.protocol == 58 {
			gateway.forwardEcho(frame[:length], parsed)

			continue
		}

		destination := netip.AddrPortFrom(parsed.destination, parsed.port)
		if parsed.protocol == 17 && gateway.policy.servesDNS(destination) {
			gateway.forwardDNSPacket(frame[:length], parsed)

			continue
		}

		protocol := ipv4.ProtocolNumber

		if parsed.source.Is6() {
			protocol = ipv6.ProtocolNumber
		}

		// MakeWithData copies the reused frame into netstack-owned storage.
		packet := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame[:length])})
		gateway.link.InjectInbound(protocol, packet)
		packet.DecRef()
	}
}

func (gateway *Gateway) writePackets() {
	defer gateway.workers.Done()

	for {
		packet := gateway.link.ReadContext(gateway.ctx)
		if packet == nil {
			return
		}

		err := gateway.writePacket(packet)
		packet.DecRef()

		if err != nil {
			gateway.logTransportEnd("packet_write", err)
			gateway.transport.Close()

			return
		}
	}
}

func (gateway *Gateway) writePacket(packet *stack.PacketBuffer) error {
	length := packet.Size()
	if length > networkMTU {
		return errNetworkPacket
	}

	gateway.writeMutex.Lock()
	defer gateway.writeMutex.Unlock()

	// Copy views directly while the packet is alive, skipping unused header space.
	views, offset := packet.AsViewList()
	written := 2

	for view := views.Front(); view != nil; view = view.Next() {
		data := view.AsSlice()
		if offset >= len(data) {
			offset -= len(data)

			continue
		}

		written += copy(gateway.writeBuffer[written:], data[offset:])
		offset = 0
	}

	return gateway.flushFrame(length)
}

func (gateway *Gateway) writeFrame(packet []byte) error {
	if len(packet) > networkMTU {
		return errNetworkPacket
	}

	gateway.writeMutex.Lock()
	defer gateway.writeMutex.Unlock()

	copy(gateway.writeBuffer[2:], packet)

	return gateway.flushFrame(len(packet))
}

// flushFrame requires writeMutex so packets and heartbeats share one framing buffer.
func (gateway *Gateway) flushFrame(length int) error {
	binary.BigEndian.PutUint16(gateway.writeBuffer[:2], uint16(length))

	gateway.transport.SetWriteDeadline(time.Now().Add(networkDialTimeout))

	written, err := gateway.transport.Write(gateway.writeBuffer[:length+2])
	if err == nil && written != length+2 {
		return io.ErrShortWrite
	}

	return err
}

func (gateway *Gateway) WaitReady(ctx context.Context) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()

	select {
	case <-gateway.ready:
		return nil
	case <-gateway.done:
		return errors.New("network gateway transport failed before readiness")
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("guest network helper did not connect")
	}
}

func NewService(config Config, dns DNSConfig, ca *Authority, credentials *Credentials, output io.Writer) (*Service, error) {
	err := dns.Validate()
	if err != nil {
		return nil, err
	}

	if config.InspectHTTPS() && (ca == nil || credentials == nil) {
		return nil, errors.New("HTTPS credential interception requires an authority and credentials")
	}

	// Keep Unix socket paths short even when the image directory is deeply nested.
	directory, err := os.MkdirTemp("", "ct-")
	if err != nil {
		return nil, err
	}

	err = protectNetworkDirectory(directory)
	if err != nil {
		os.RemoveAll(directory)

		return nil, err
	}

	// RFC 4193: one random 40-bit global ID per VM, subnet zero, guest ::2.
	address := [16]byte{0xfd, 15: 2}
	rand.Read(address[1:6])

	service := &Service{
		directory:     directory,
		guestAddress6: netip.AddrFrom16(address),
		config:        config,
		dns:           dns,
		ca:            ca,
		credentials:   credentials,
		logger:        newNetworkLogger(output),
		nextPort:      sessionwire.LastReservedPort,
		gateways:      make(map[*Gateway]struct{}),
	}

	return service, nil
}

func (service *Service) start(ctx context.Context, sessionID string, values []string, endpoint sessionwire.Network) (*Gateway, error) {
	config := service.config
	config.Ports = values

	policy, err := compileNetworkPolicy(config)
	if err != nil {
		return nil, err
	}

	ports, err := config.ResolvePorts()
	if err != nil {
		return nil, err
	}

	if config.Mode != "closed" {
		policy.guestAddress6 = service.guestAddress6
		policy.dns = newDNSCache()

		err = policy.refreshLocal()
		if err != nil {
			return nil, fmt.Errorf("inspect host networks: %w", err)
		}
	}

	service.mutex.Lock()

	if service.gateways == nil || ctx.Err() != nil {
		service.mutex.Unlock()

		return nil, context.Canceled
	}

	if config.Mode == "closed" {
		service.mutex.Unlock()

		return nil, nil
	}

	if endpoint.Port == 0 {
		// Never recycle a VSOCK port within a VM, even after an interrupted attach.
		service.nextPort++

		endpoint = sessionwire.Network{Port: service.nextPort, Token: rand.Text()}
	}

	ctx, cancel := context.WithCancel(ctx)
	gateway := &Gateway{
		service:     service,
		sessionID:   sessionID,
		ctx:         ctx,
		cancel:      cancel,
		policy:      policy,
		dnsQueries:  make(map[string]*dnsQueryFlight, dnsQueryConcurrency),
		dnsRequests: make(chan struct{}, dnsRequestConcurrency),
		dnsBuffers:  make(chan []byte, dnsQueryConcurrency),
		endpoint:    endpoint,
		ready:       make(chan struct{}),
		done:        make(chan struct{}),
		stopped:     make(chan struct{}),
		flows:       make(chan struct{}, networkConnections),
		sockets:     make(chan struct{}, networkConnections),
		requests:    make(chan struct{}, 64),
		connections: make(map[net.Conn]struct{}, networkConnections*2),
		link:        channel.New(128, networkMTU, ""),
	}

	service.gateways[gateway] = struct{}{}
	service.mutex.Unlock()

	address := service.PortPath(endpoint.Port)

	gateway.listener, err = net.Listen("unix", address)
	if err != nil {
		cancel()

		gateway.unregister()
		close(gateway.stopped)

		return nil, fmt.Errorf("listen for vsock gateway (Unix socket path %q): %w", address, err)
	}

	// Startup must finish adding listeners before cancellation can close them.
	err = gateway.open(ports)
	context.AfterFunc(ctx, gateway.shutdown)

	if err != nil {
		return nil, errors.Join(err, gateway.Close())
	}

	return gateway, nil
}

func (gateway *Gateway) open(ports []Port) error {
	config := gateway.service.config

	gateway.stack = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocolWithOptions(ipv4.Options{AllowExternalLoopbackTraffic: config.AllowLoopback}), ipv6.NewProtocolWithOptions(ipv6.Options{AllowExternalLoopbackTraffic: config.AllowLoopback})},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})

	gateway.dnsTransport = gateway.newDNSTransport()

	stackErr := configureNetworkStack(gateway)
	if stackErr != nil {
		return fmt.Errorf("configure network stack: %s", stackErr)
	}

	gateway.record(networkEvent{protocol: "GATEWAY", action: "START", reason: config.Mode})

	err := gateway.publishPorts(ports)
	if err != nil {
		return err
	}

	gateway.workers.Add(1)
	go gateway.serve()

	return gateway.ctx.Err()
}

func configureNetworkStack(gateway *Gateway) tcpip.Error {
	stackErr := gateway.stack.CreateNIC(1, gateway.link)
	if stackErr != nil {
		return stackErr
	}

	stackErr = gateway.stack.SetPromiscuousMode(1, true)
	if stackErr != nil {
		return stackErr
	}

	stackErr = gateway.stack.SetSpoofing(1, true)
	if stackErr != nil {
		return stackErr
	}

	address := tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: netip.PrefixFrom(publishAddress, publishAddress.BitLen()),
	}

	stackErr = gateway.stack.AddProtocolAddress(1, address, stack.AddressProperties{})
	if stackErr != nil {
		return stackErr
	}

	gateway.stack.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}, {Destination: header.IPv6EmptySubnet, NIC: 1}})

	send := tcpip.TCPSendBufferSizeRangeOption{Min: 4096, Default: networkBuffer, Max: networkBuffer}
	receive := tcpip.TCPReceiveBufferSizeRangeOption{Min: 4096, Default: networkBuffer, Max: networkBuffer}

	stackErr = gateway.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &send)
	if stackErr != nil {
		return stackErr
	}

	stackErr = gateway.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &receive)
	if stackErr != nil {
		return stackErr
	}

	stackErr = gateway.stack.SetTransportProtocolOption(tcp.ProtocolNumber, new(tcpip.TCPSynRetriesOption(2)))
	if stackErr != nil {
		return stackErr
	}

	forwardTCP := tcp.NewForwarder(gateway.stack, networkBuffer, networkConnections, gateway.forwardTCP)
	forwardUDP := udp.NewForwarder(gateway.stack, gateway.forwardUDP)

	gateway.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, forwardTCP.HandlePacket)
	gateway.stack.SetTransportProtocolHandler(udp.ProtocolNumber, forwardUDP.HandlePacket)

	return nil
}

func networkEndpointDestination(endpoint stack.TransportEndpointID) netip.AddrPort {
	return netip.AddrPortFrom(endpoint.Local.Addr().Unmap(), endpoint.Local.Port())
}

func relayNetworkDatagrams(guest, host net.Conn) {
	finished := make(chan struct{})

	guestIdle := &networkIdleConn{Conn: guest, readTimeout: 30 * time.Second, writeTimeout: 30 * time.Second}
	hostIdle := &networkIdleConn{Conn: host, readTimeout: 30 * time.Second, writeTimeout: 30 * time.Second}

	go func() {
		defer close(finished)
		copyNetworkDatagrams(hostIdle, guestIdle)
	}()

	copyNetworkDatagrams(guestIdle, hostIdle)

	<-finished
}

func copyNetworkDatagrams(destination, source net.Conn) {
	defer destination.Close()
	defer source.Close()

	var data [networkBuffer]byte

	for {
		length, err := source.Read(data[:])
		if err != nil {
			return
		}

		// Unlike stream copying, an empty UDP datagram must still be forwarded.
		_, err = destination.Write(data[:length])
		if err != nil {
			return
		}
	}
}

func networkDeadline(deadline time.Time, timeout time.Duration) time.Time {
	idle := time.Now().Add(timeout)
	if deadline.IsZero() || idle.Before(deadline) {
		return idle
	}

	return deadline
}
