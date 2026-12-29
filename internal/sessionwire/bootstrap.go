package sessionwire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"time"
)

const (
	bootstrapChunk = 128 << 10
	bootstrapIdle  = 30 * time.Second
)

type BootstrapSocket interface {
	io.ReadWriter
	SetDeadline(time.Time) error
}

type chunkWriter struct {
	socket BootstrapSocket
	header [4]byte
}

func (writer *chunkWriter) Write(data []byte) (int, error) {
	total := 0

	for len(data) > 0 {
		size := min(len(data), bootstrapChunk)
		binary.LittleEndian.PutUint32(writer.header[:], uint32(size))

		err := writer.socket.SetDeadline(time.Now().Add(bootstrapIdle))
		if err != nil {
			return total, err
		}

		err = writeFull(writer.socket, writer.header[:])
		if err != nil {
			return total, err
		}

		count, err := writer.socket.Write(data[:size])
		total += count

		if err != nil {
			return total, err
		}

		if count != size {
			return total, io.ErrShortWrite
		}

		data = data[count:]
	}

	return total, nil
}

// Only an explicit zero-length chunk commits a transfer. In particular,
// losing the host mid-copy must never replace a file with its prefix.
func SendBootstrap(socket BootstrapSocket, stream func(io.Writer) error) error {
	writer := bufio.NewWriterSize(&chunkWriter{socket: socket}, bootstrapChunk)

	err := stream(writer)
	if err != nil {
		return err
	}

	err = writer.Flush()
	if err != nil {
		return err
	}

	err = socket.SetDeadline(time.Now().Add(bootstrapIdle))
	if err != nil {
		return err
	}

	var end [4]byte

	err = writeFull(socket, end[:])
	if err != nil {
		return err
	}

	// Keep the host endpoint open until the guest has drained the proxy.
	_, err = io.ReadFull(socket, end[:1])
	if err != nil {
		return err
	}

	if end[0] != 0 {
		return errors.New("invalid bootstrap acknowledgment")
	}

	return nil
}

func ReceiveBootstrap(socket BootstrapSocket, output io.Writer) error {
	buffer := make([]byte, bootstrapChunk)

	for {
		err := socket.SetDeadline(time.Now().Add(bootstrapIdle))
		if err != nil {
			return err
		}

		_, err = io.ReadFull(socket, buffer[:4])
		if err != nil {
			return err
		}

		size := binary.LittleEndian.Uint32(buffer[:4])
		if size == 0 {
			return writeFull(socket, buffer[:1])
		}

		if size > bootstrapChunk {
			return io.ErrShortBuffer
		}

		_, err = io.ReadFull(socket, buffer[:size])
		if err != nil {
			return err
		}

		err = writeFull(output, buffer[:size])
		if err != nil {
			return err
		}
	}
}
