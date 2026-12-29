package sessionwire

import (
	"errors"
	"io"
	"slices"
	"sync"
	"time"
)

const (
	queueSize     = 64
	coalesceLimit = 4096
)

// Only terminal output is kept raw so adjacent reads can be combined.
type queuedFrame struct {
	Kind string
	ID   string
	Data []byte
}

type transportQueue struct {
	id     string
	frames [queueSize]queuedFrame
	head   int
	count  int
	close  queuedFrame
	resize queuedFrame
	final  queuedFrame
	space  chan struct{}
}

// Transport serializes a shared stream fairly, with bounded storage per session.
// Close and resize bypass data; cleanup follows all accepted output for its ID.
type Transport struct {
	mutex       sync.Mutex
	queues      []*transportQueue
	next        int
	wake        chan struct{}
	writer      Writer
	failure     error
	fatal       func(error)
	ack         chan struct{}
	awaitingAck bool
	done        chan struct{}
}

var ErrQueueFull = errors.New("session transport queue exhausted")

func (transport *Transport) Write(frame Frame) error {
	pending, err := prepareFrame(frame)
	if err != nil {
		return err
	}

	_, err = transport.enqueue(pending)

	return err
}

// WriteWait applies bounded backpressure only to the calling session's worker.
func (transport *Transport) WriteWait(frame Frame) error {
	pending, err := prepareFrame(frame)
	if err != nil {
		return err
	}

	space, err := transport.enqueue(pending)
	if !errors.Is(err, ErrQueueFull) {
		return err
	}

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()

	for errors.Is(err, ErrQueueFull) {
		select {
		case <-space:
			space, err = transport.enqueue(pending)
		case <-transport.done:
			return io.ErrClosedPipe
		case <-deadline.C:
			return ErrQueueFull
		}
	}

	return err
}

// Receive acknowledges complete frames before dispatch. The shared stream
// has at most one outstanding frame in each direction.
func (transport *Transport) Receive(frame Frame) error {
	if frame.Kind == "ack" {
		transport.mutex.Lock()
		defer transport.mutex.Unlock()

		if !transport.awaitingAck || frame.ID != "" || len(frame.Data) != 0 {
			return errors.New("unexpected session transport acknowledgment")
		}

		transport.awaitingAck = false
		transport.ack <- struct{}{}

		return nil
	}

	return transport.writer.Write(Frame{Kind: "ack"})
}

func (transport *Transport) enqueue(frame queuedFrame) (<-chan struct{}, error) {
	transport.mutex.Lock()
	defer transport.mutex.Unlock()

	if transport.failure != nil {
		return nil, transport.failure
	}

	var queue *transportQueue

	for _, candidate := range transport.queues {
		if candidate.id == frame.ID {
			queue = candidate

			break
		}
	}

	if queue == nil {
		if len(transport.queues) == 64 {
			return nil, ErrQueueFull
		}

		queue = &transportQueue{id: frame.ID, space: make(chan struct{}, 1)}
		transport.queues = append(transport.queues, queue)
	}

	switch frame.Kind {
	case "close":
		queue.close = frame
	case "resize":
		queue.resize = frame
	case "cleaned":
		queue.final = frame
	default:
		if queue.count == queueSize {
			return queue.space, ErrQueueFull
		}

		queue.frames[(queue.head+queue.count)%queueSize] = frame
		queue.count++
	}

	select {
	case transport.wake <- struct{}{}:
	default:
	}

	return nil, nil
}

func (transport *Transport) Close(err error) {
	if err == nil {
		err = io.ErrClosedPipe
	}

	transport.mutex.Lock()

	first := transport.failure == nil
	if first {
		transport.failure = err
		transport.awaitingAck = false
		transport.queues = nil
		close(transport.done)
	}

	transport.mutex.Unlock()

	if first {
		transport.fatal(err)

		select {
		case transport.wake <- struct{}{}:
		default:
		}
	}
}

func (transport *Transport) forward() {
	deadline := time.NewTimer(time.Hour)
	defer deadline.Stop()

	for range transport.wake {
		for {
			transport.mutex.Lock()
			failed := transport.failure != nil
			frame := transport.take()

			// A fast peer can acknowledge before Write returns.
			transport.awaitingAck = frame.Kind != ""
			transport.mutex.Unlock()

			if failed {
				return
			}

			if frame.Kind == "" {
				break
			}

			var err error

			if frame.Kind == "output" || frame.Kind == "stderr" {
				err = transport.writer.Write(Frame{Kind: frame.Kind, ID: frame.ID, Data: frame.Data})
			} else {
				err = transport.writer.writeEncoded(frame.Data)
			}

			if err != nil {
				transport.Close(err)

				return
			}

			deadline.Reset(5 * time.Second)

			select {
			case <-transport.ack:
			case <-transport.done:
				return
			case <-deadline.C:
				transport.Close(errors.New("shared session transport acknowledgment timed out"))

				return
			}
		}
	}
}

func (transport *Transport) take() queuedFrame {
	for _, queue := range transport.queues {
		if queue.close.Kind != "" {
			// An attachment must reach the broker before its cancellation.
			if queue.startsSession() {
				return queue.pop()
			}

			frame := queue.close

			queue.close = queuedFrame{}
			queue.resize = queuedFrame{}
			clear(queue.frames[:])
			queue.count = 0

			select {
			case queue.space <- struct{}{}:
			default:
			}

			return frame
		}
	}

	for len(transport.queues) > 0 {
		transport.next %= len(transport.queues)
		queue := transport.queues[transport.next]

		if queue.resize.Kind != "" && !queue.startsSession() {
			frame := queue.resize

			queue.resize = queuedFrame{}

			transport.next++

			return frame
		}

		if queue.count > 0 {
			frame := queue.pop()

			if frame.Kind == "output" || frame.Kind == "stderr" {
				// Combine only ready bytes, capped at one PTY read per scheduling turn.
				length := len(frame.Data)
				count := 0

				for count < queue.count {
					pending := &queue.frames[(queue.head+count)%queueSize]
					if pending.Kind != frame.Kind || len(pending.Data) > coalesceLimit-length {
						break
					}

					length += len(pending.Data)
					count++
				}

				if count > 0 {
					frame.Data = slices.Grow(frame.Data, length-len(frame.Data))

					for range count {
						pending := &queue.frames[queue.head]
						frame.Data = append(frame.Data, pending.Data...)
						*pending = queuedFrame{}

						queue.head = (queue.head + 1) % queueSize
						queue.count--
					}
				}
			}

			transport.next++

			return frame
		}

		frame := queue.final

		transport.queues = slices.Delete(transport.queues, transport.next, transport.next+1)

		if frame.Kind != "" {
			return frame
		}
	}

	return queuedFrame{}
}

func (queue *transportQueue) startsSession() bool {
	kind := queue.frames[queue.head].Kind

	return kind == "open" || kind == "discard"
}

func (queue *transportQueue) pop() queuedFrame {
	frame := queue.frames[queue.head]
	queue.frames[queue.head] = queuedFrame{}
	queue.head = (queue.head + 1) % queueSize
	queue.count--

	select {
	case queue.space <- struct{}{}:
	default:
	}

	return frame
}

func NewTransport(output io.Writer, fatal func(error)) *Transport {
	transport := &Transport{
		queues: make([]*transportQueue, 0, MaxSessions),
		wake:   make(chan struct{}, 1),
		writer: Writer{Output: output},
		fatal:  fatal,
		ack:    make(chan struct{}, 1),
		done:   make(chan struct{}),
	}

	go transport.forward()

	return transport
}

func prepareFrame(frame Frame) (queuedFrame, error) {
	pending := queuedFrame{Kind: frame.Kind, ID: frame.ID}

	switch frame.Kind {
	case "ack":
		return queuedFrame{}, errors.New("cannot queue session acknowledgment")
	case "output", "stderr":
		// Bound both the base64 data and worst-case JSON escaping of the ID.
		if len(frame.Data) > MaxInput || len(frame.ID) > MaxInput {
			return queuedFrame{}, ErrFrameTooLarge
		}

		pending.Data = slices.Clone(frame.Data)
	default:
		// Reject oversized metadata at the caller, before it reaches the shared writer.
		data, err := encodeFrame(frame)
		if err != nil {
			return queuedFrame{}, err
		}

		pending.Data = data
	}

	return pending, nil
}
