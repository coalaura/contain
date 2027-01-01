// Package sessionwire provides bounded framing for the private session transports.
package sessionwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

const (
	MaxFrame          = 1 << 20
	MaxInput          = 64 << 10
	MaxSessions       = 24
	SessionPorts      = 24
	NetworkPort       = 1024
	FusePort          = 1025
	BootstrapPort     = 1026
	BrokerPort        = 1027
	HealthPort        = 1028
	LastReservedPort  = HealthPort
	HealthErrorPrefix = "INITDC_HEALTH_ERROR:"
)

// DesktopCache requests a separate broker transfer before the viewer connects.
const (
	DesktopReady byte = iota
	DesktopPrivate
	DesktopCache
)

type Network struct {
	Port  uint32
	Token string
}

type Mount struct {
	Tag       string
	Path      string
	Readonly  bool
	PCIBus    int    `json:",omitempty"`
	FuseToken string `json:",omitempty"`
}

type Temporary struct {
	Backing   string
	Size      uint64 `json:",omitempty"`
	Directory string `json:",omitempty"`
}

type Frame struct {
	Kind        string
	ID          string
	Data        []byte    `json:",omitempty"`
	Mounts      []Mount   `json:",omitempty"`
	Snapshots   []string  `json:",omitempty"`
	Command     string    `json:",omitempty"`
	Directory   string    `json:",omitempty"`
	Interactive bool      `json:",omitempty"`
	Graceful    bool      `json:",omitempty"`
	GPU         bool      `json:",omitempty"`
	CheckDisk   bool      `json:",omitempty"`
	DiskPercent int       `json:",omitempty"`
	Terminal    Terminal  `json:",omitzero"`
	Tmp         Temporary `json:",omitzero"`
	Desktop     *Network  `json:",omitempty"`
	Network     Network   `json:",omitzero"`
	Columns     uint16    `json:",omitempty"`
	Rows        uint16    `json:",omitempty"`
	Status      int       `json:",omitempty"`
	Error       string    `json:",omitempty"`
}

type Writer struct {
	mutex   sync.Mutex
	Output  io.Writer
	failure error
}

var ErrFrameTooLarge = errors.New("session frame too large")

func (writer *Writer) Write(frame Frame) error {
	data, err := encodeFrame(frame)
	if err != nil {
		return err
	}

	return writer.writeEncoded(data)
}

func (writer *Writer) writeEncoded(data []byte) error {
	var header [4]byte

	binary.BigEndian.PutUint32(header[:], uint32(len(data)))

	writer.mutex.Lock()
	defer writer.mutex.Unlock()

	if writer.failure != nil {
		return writer.failure
	}

	writer.failure = writeFull(writer.Output, header[:])
	if writer.failure != nil {
		return writer.failure
	}

	writer.failure = writeFull(writer.Output, data)
	return writer.failure
}

func Read(reader io.Reader) (Frame, error) {
	var header [4]byte

	_, err := io.ReadFull(reader, header[:])
	if err != nil {
		return Frame{}, err
	}

	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > MaxFrame {
		return Frame{}, errors.New("invalid session frame length")
	}

	data := make([]byte, length)

	_, err = io.ReadFull(reader, data)
	if err != nil {
		return Frame{}, err
	}

	var frame Frame

	err = json.Unmarshal(data, &frame)
	if err != nil {
		return Frame{}, err
	}

	if frame.Kind == "" {
		return Frame{}, errors.New("missing session frame kind")
	}

	return frame, nil
}

func encodeFrame(frame Frame) ([]byte, error) {
	if frame.Kind == "" {
		return nil, errors.New("missing session frame kind")
	}

	data, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}

	if len(data) > MaxFrame {
		return nil, ErrFrameTooLarge
	}

	return data, nil
}

func writeFull(writer io.Writer, data []byte) error {
	written, err := writer.Write(data)
	if err == nil && written != len(data) {
		return io.ErrShortWrite
	}

	return err
}
