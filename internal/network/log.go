package network

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	networkLogRate = 100
	errSocketLimit = networkFailure("gateway socket limit")
	errFlowLimit   = networkFailure("gateway flow limit")
)

// Only fixed diagnostics may cross the boundary from upstream errors to logs.
type networkFailure string

type networkEvent struct {
	protocol    string
	action      string
	target      string
	destination netip.AddrPort
	reason      string
	method      string
	queryType   string
	result      string
	status      int
	started     time.Time
	source      netip.Addr
	ipProtocol  byte
	icmpType    byte
	icmpCode    byte
	hasICMP     bool
}

type networkLogger struct {
	mutex      sync.Mutex
	output     io.Writer
	buffer     []byte
	window     time.Time
	count      int
	suppressed uint64
}

func (failure networkFailure) Error() string {
	return string(failure)
}

func (gateway *Gateway) record(event networkEvent) {
	logger := gateway.service.logger
	if logger == nil {
		return
	}

	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	now := time.Now()
	if now.Sub(logger.window) >= time.Second {
		logger.flushSuppressed(now)

		logger.window = now
		logger.count = 0
	}

	if logger.count >= networkLogRate && event.protocol != "GATEWAY" {
		logger.suppressed++

		return
	}

	logger.count++

	logger.buffer = now.UTC().AppendFormat(logger.buffer[:0], "2006-01-02T15:04:05.000Z")
	logger.buffer = append(logger.buffer, ' ')
	logger.buffer = append(logger.buffer, event.protocol...)
	logger.buffer = append(logger.buffer, ' ')
	logger.buffer = append(logger.buffer, event.action...)

	logger.field("session", gateway.sessionID)
	logger.field("target", event.target)

	if event.source.IsValid() {
		logger.buffer = append(logger.buffer, " src="...)
		logger.buffer = event.source.AppendTo(logger.buffer)
		logger.buffer = append(logger.buffer, " ip_protocol="...)
		logger.buffer = strconv.AppendUint(logger.buffer, uint64(event.ipProtocol), 10)
	}

	if event.destination.IsValid() {
		logger.buffer = append(logger.buffer, " dst="...)

		if event.destination.Port() == 0 {
			logger.buffer = event.destination.Addr().AppendTo(logger.buffer)
		} else {
			logger.buffer = event.destination.AppendTo(logger.buffer)
		}
	}

	if event.hasICMP {
		logger.buffer = append(logger.buffer, " icmp_type="...)
		logger.buffer = strconv.AppendUint(logger.buffer, uint64(event.icmpType), 10)
		logger.buffer = append(logger.buffer, " icmp_code="...)
		logger.buffer = strconv.AppendUint(logger.buffer, uint64(event.icmpCode), 10)
	}

	logger.field("method", event.method)
	logger.field("type", event.queryType)
	logger.field("result", event.result)
	logger.field("reason", event.reason)

	if event.status != 0 {
		logger.buffer = append(logger.buffer, " status="...)
		logger.buffer = strconv.AppendInt(logger.buffer, int64(event.status), 10)
	}

	if !event.started.IsZero() {
		logger.buffer = append(logger.buffer, " duration_ms="...)
		logger.buffer = strconv.AppendInt(logger.buffer, now.Sub(event.started).Milliseconds(), 10)
	}

	logger.buffer = append(logger.buffer, '\n')
	logger.output.Write(logger.buffer)
}

func (logger *networkLogger) field(name, value string) {
	if value == "" {
		return
	}

	// Bound and quote peer-controlled names so they cannot forge lines or terminal escapes.
	if len(value) > 253 {
		value = value[:253]
	}

	logger.buffer = append(logger.buffer, ' ')
	logger.buffer = append(logger.buffer, name...)
	logger.buffer = append(logger.buffer, '=')
	logger.buffer = strconv.AppendQuoteToASCII(logger.buffer, value)
}

func (logger *networkLogger) flush() {
	if logger == nil {
		return
	}

	logger.mutex.Lock()
	defer logger.mutex.Unlock()

	logger.flushSuppressed(time.Now())
}

func (logger *networkLogger) flushSuppressed(now time.Time) {
	if logger.suppressed == 0 {
		return
	}

	logger.buffer = now.UTC().AppendFormat(logger.buffer[:0], "2006-01-02T15:04:05.000Z")
	logger.buffer = append(logger.buffer, " LOG SUPPRESSED count="...)
	logger.buffer = strconv.AppendUint(logger.buffer, logger.suppressed, 10)
	logger.buffer = append(logger.buffer, '\n')

	logger.output.Write(logger.buffer)
	logger.suppressed = 0
}

func (gateway *Gateway) logConnection(protocol string, destination netip.AddrPort, err error) {
	action, reason := networkLogResult(err, "connection failed")
	gateway.record(networkEvent{protocol: protocol, action: action, destination: destination, reason: reason})
}

func (gateway *Gateway) logPublishFailure(protocol string, host netip.AddrPort, err error) {
	if gateway.ctx.Err() != nil {
		return
	}

	reason := networkFailureReason(err, "guest connection failed")
	gateway.record(networkEvent{protocol: protocol, action: "PUBLISH_FAIL", destination: host, reason: reason})
}

func (gateway *Gateway) logTLSFailure(destination netip.AddrPort, err error, reason string) {
	networkError, ok := errors.AsType[net.Error](err)
	if ok && networkError.Timeout() {
		reason += ": timeout"
	}

	gateway.record(networkEvent{protocol: "TLS", action: "ERROR", destination: destination, reason: reason})
}

func (gateway *Gateway) logTransportEnd(stage string, err error) {
	_, reason := networkLogResult(err, "connection failed")

	eof := errors.Is(err, io.EOF)
	if errors.Is(err, io.ErrUnexpectedEOF) || eof && stage == "frame_payload" {
		reason = "truncated_frame"
	} else if eof {
		reason = "eof"
	}

	event := networkEvent{protocol: "GATEWAY", action: "DISCONNECTED", target: stage, reason: reason}

	// The guest stops its relay before reporting completion over a separate
	// channel. Only the session owner can distinguish that from a lost relay.
	operation, socketError := errors.AsType[*net.OpError](err)
	peerClosed := eof || socketError && !operation.Timeout()

	if gateway.ctx.Err() != nil {
		event.action = "CLOSED"
	} else if peerClosed && (stage == "frame_header" || stage == "heartbeat_write" || stage == "packet_write") {
		// Both packet pumps can observe the same close.
		gateway.transportEnd.CompareAndSwap(nil, &event)

		return
	}

	gateway.record(event)
}

// LogSessionEnd resolves a pending peer close after the gateway has drained.
func (gateway *Gateway) LogSessionEnd(expected bool) {
	if gateway == nil {
		return
	}

	event := gateway.transportEnd.Swap(nil)
	if event == nil {
		return
	}

	if expected {
		event.action = "CLOSED"
	}

	gateway.record(*event)
}

func (gateway *Gateway) logDNS(query *dnsmessage.Message, response []byte, started time.Time, source string) {
	if gateway.service.logger == nil || len(response) < 4 {
		return
	}

	code := dnsmessage.RCode(response[3] & 15)
	action := "REPLY"

	if code == dnsmessage.RCodeRefused {
		action = "DENY"
	} else if code != dnsmessage.RCodeSuccess {
		action = "ERROR"

		if code == dnsmessage.RCodeNameError {
			source = "DNS name not found"
		}
	}

	// DNS labels can contain URL and header syntax even in a valid packet.
	target := strings.TrimSuffix(query.Questions[0].Name.String(), ".")
	if strings.ContainsAny(target, `/\?#@:=&`) {
		target = ""
	}

	gateway.record(networkEvent{
		protocol:  "DNS",
		action:    action,
		target:    target,
		queryType: strings.TrimPrefix(query.Questions[0].Type.String(), "Type"),
		result:    strings.TrimPrefix(code.String(), "RCode"),
		reason:    source,
		started:   started,
	})
}

func (gateway *Gateway) logPacketDrop(parsed networkPacket, err error) {
	if !errors.Is(err, errNetworkDenied) {
		reason := "malformed or unsupported"

		packetError, ok := errors.AsType[networkPacketError](err)
		if ok {
			reason = string(packetError)
		}

		gateway.record(networkEvent{
			protocol:    "PACKET",
			action:      "DROP",
			source:      parsed.source,
			destination: netip.AddrPortFrom(parsed.destination, parsed.port),
			ipProtocol:  parsed.protocol,
			icmpType:    parsed.icmpType,
			icmpCode:    parsed.icmpCode,
			hasICMP:     parsed.hasICMP,
			reason:      reason,
		})

		return
	}

	protocol := "ICMP"

	switch parsed.protocol {
	case 6:
		protocol = "TCP"
	case 17:
		protocol = "UDP"
	}

	gateway.logConnection(protocol, netip.AddrPortFrom(parsed.destination, parsed.port), err)
}

func newNetworkLogger(output io.Writer) *networkLogger {
	if output == nil {
		return nil
	}

	return &networkLogger{output: output, buffer: make([]byte, 0, 4096)}
}

func networkCredentialResult(err error) (string, string) {
	switch {
	case errors.Is(err, errCredentialEndpoint):
		return "DENY", errCredentialEndpoint.Error()
	case errors.Is(err, errOAuthEndpoint):
		return "DENY", errOAuthEndpoint.Error()
	case errors.Is(err, context.Canceled):
		return "CANCEL", "host OAuth request canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "CANCEL", "host OAuth request deadline exceeded"
	}

	credential, known := errors.AsType[oauthFailure](err)
	if known {
		return "ERROR", credential.Error()
	}

	denial, denied := errors.AsType[networkDenial](err)
	if denied {
		return "DENY", "host OAuth refresh denied by network policy: " + string(denial)
	}

	failure, failed := errors.AsType[networkFailure](err)
	if failed {
		return "ERROR", "host OAuth refresh: " + string(failure)
	}

	return "ERROR", "host OAuth authorization unavailable; check host login and credential storage"
}

func networkLogResult(err error, fallback string) (string, string) {
	if err == nil {
		return "ALLOW", ""
	}

	denial, denied := errors.AsType[networkDenial](err)
	if denied {
		return "DENY", string(denial)
	}

	if errors.Is(err, context.Canceled) {
		return "CANCEL", "session canceled"
	}

	return "ERROR", networkFailureReason(err, fallback)
}

func networkFailureReason(err error, fallback string) string {
	failure, known := errors.AsType[networkFailure](err)
	if known {
		return string(failure)
	}

	networkError, ok := errors.AsType[net.Error](err)
	if errors.Is(err, context.DeadlineExceeded) || ok && networkError.Timeout() {
		return "timeout"
	}

	_, dns := errors.AsType[*net.DNSError](err)
	if dns {
		return "DNS lookup failed"
	}

	if errors.Is(err, errDNSMessage) {
		return "invalid DNS upstream response"
	}

	if networkCertificateError(err) {
		return "upstream TLS certificate verification failed"
	}

	_, record := errors.AsType[tls.RecordHeaderError](err)
	_, alert := errors.AsType[tls.AlertError](err)

	if record || alert {
		return "upstream TLS failed"
	}

	operation, ok := errors.AsType[*net.OpError](err)
	if ok {
		switch operation.Op {
		case "dial", "connect":
			return "connection failed"
		case "remote error", "local error":
			return "upstream TLS alert"
		}
	}

	// Raw errors may contain credentials, URLs or upstream-controlled text.
	return fallback
}

func networkCertificateError(err error) bool {
	_, verification := errors.AsType[*tls.CertificateVerificationError](err)
	_, unknownAuthority := errors.AsType[x509.UnknownAuthorityError](err)

	return verification || unknownAuthority
}

func networkLogMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "DELETE", "CONNECT", "OPTIONS", "TRACE", "PATCH":
		return method
	default:
		return "OTHER"
	}
}
