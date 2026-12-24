// Package vmrpc implements the bounded subset of OpenVMM's ttrpc VM service used by Contain.
package vmrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

const MaxMessage = 1 << 20

type Client struct {
	gate    chan struct{}
	conn    net.Conn
	stream  uint32
	failure error
}

func (client *Client) Close() error {
	return client.conn.Close()
}

func (client *Client) Call(method string, payload []byte) error {
	return client.CallContext(context.Background(), method, payload)
}

func (client *Client) CallContext(ctx context.Context, method string, payload []byte) error {
	_, err := client.CallWithDelivery(ctx, method, payload)
	return err
}

// CallWithDelivery reports whether any bytes of this request may have been sent.
// A failed connection can still leave the current request entirely unsent.
func (client *Client) CallWithDelivery(parent context.Context, method string, payload []byte) (sent bool, result error) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()

	select {
	case client.gate <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}

	defer func() {
		<-client.gate
	}()

	// The gate and cancellation can become ready together.
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	if client.failure != nil {
		return false, client.failure
	}

	reusable := false

	defer func() {
		// A partial exchange cannot be reused: a late reply could belong to the previous call.
		if !reusable && result != nil {
			client.failure = result
			client.conn.Close()
		}
	}()

	client.stream += 2

	request := Message(String(1, "vmservice.VM"), String(2, method), Bytes(3, payload), Number(4, uint64(20*time.Second)))
	if len(request) > MaxMessage {
		reusable = true

		return false, errors.New("OpenVMM RPC request too large")
	}

	var header [10]byte

	binary.BigEndian.PutUint32(header[:4], uint32(len(request)))
	binary.BigEndian.PutUint32(header[4:8], client.stream)
	header[8] = 1

	frame := append(header[:], request...)

	deadline, _ := ctx.Deadline()

	err := client.conn.SetDeadline(deadline)
	if err != nil {
		return false, err
	}

	if ctx.Err() != nil {
		reusable = true

		return false, ctx.Err()
	}

	written, err := client.conn.Write(frame)
	if err != nil {
		// A deadline can expire between the context check and the first byte.
		reusable = written == 0 && (errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))

		return written != 0, err
	}

	if written != len(frame) {
		return true, io.ErrShortWrite
	}

	_, err = io.ReadFull(client.conn, header[:])
	if err != nil {
		return true, err
	}

	length := binary.BigEndian.Uint32(header[:4])
	if length > MaxMessage || binary.BigEndian.Uint32(header[4:8]) != client.stream || header[8] != 2 {
		return true, errors.New("invalid OpenVMM RPC response")
	}

	response := make([]byte, length)

	_, err = io.ReadFull(client.conn, response)
	if err != nil {
		return true, err
	}

	status, err := Field(response, 1)
	if err != nil {
		return true, err
	}

	reusable = true

	if len(status) != 0 {
		message, parseErr := Field(status, 2)
		if parseErr == nil && len(message) > 0 {
			return true, fmt.Errorf("OpenVMM %s failed: %s", method, message)
		}

		return true, fmt.Errorf("OpenVMM %s failed: %x", method, status)
	}

	return true, nil
}

func New(conn net.Conn) *Client {
	return &Client{conn: conn, stream: ^uint32(0), gate: make(chan struct{}, 1)}
}

func Message(fields ...[]byte) []byte {
	length := 0

	for _, field := range fields {
		length += len(field)
	}

	result := make([]byte, 0, length)

	for _, field := range fields {
		result = append(result, field...)
	}

	return result
}

func Number(field int, value uint64) []byte {
	result := binary.AppendUvarint(nil, uint64(field<<3))

	return binary.AppendUvarint(result, value)
}

func String(field int, value string) []byte {
	return Bytes(field, []byte(value))
}

func Bytes(field int, value []byte) []byte {
	result := binary.AppendUvarint(nil, uint64(field<<3|2))
	result = binary.AppendUvarint(result, uint64(len(value)))

	return append(result, value...)
}

func Field(message []byte, wanted uint64) ([]byte, error) {
	for len(message) > 0 {
		key, size := binary.Uvarint(message)
		if size <= 0 {
			return nil, errors.New("invalid protobuf key")
		}

		message = message[size:]

		value, size := binary.Uvarint(message)
		if size <= 0 {
			return nil, errors.New("invalid protobuf value")
		}

		message = message[size:]

		switch key & 7 {
		case 0:
		case 2:
			if value > uint64(len(message)) {
				return nil, errors.New("truncated protobuf field")
			}

			if key>>3 == wanted {
				return message[:value], nil
			}

			message = message[value:]
		default:
			return nil, errors.New("unsupported protobuf field")
		}
	}

	return nil, nil
}
