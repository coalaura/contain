package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

// Match OpenVMM's 256 pages of data plus room for the FUSE headers.
const (
	fuseFrameSize = 257 * 4096
	fuseDeviceFD  = 4 // ExtraFiles after the readiness pipe.
)

func mountFuse(share *sessionwire.Mount, target string, flags uintptr, relays map[int]string) error {
	device, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		exec.Command("modprobe", "fuse").Run()
		device, err = os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	}

	if err != nil {
		return err
	}

	defer device.Close()

	options := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,allow_other,default_permissions", device.Fd())

	err = unix.Mount(share.Tag, target, "fuse", flags, options)
	if err != nil {
		return err
	}

	pid, err := launchGuestService(strings.NewReader(share.FuseToken), device, "--serve-fuse")
	if err != nil {
		device.Close()

		return errors.Join(err, detachMount(share.Path))
	}

	if relays != nil {
		relays[pid] = "FUSE relay for " + share.Path
	}

	return nil
}

func runFuseHelper() error {
	ready := os.NewFile(3, "ready")
	defer ready.Close()

	err := serveFuse(ready)
	if err != nil {
		fmt.Fprintln(ready, err)
	}

	return err
}

func serveFuse(ready *os.File) error {
	err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		return err
	}

	// Each pump has a dedicated goroutine. Blocking I/O avoids waiting on
	// the Go poller each time a large request exhausts the VSOCK credits.
	transport, err := connectGuestVSOCK(sessionwire.FusePort, true)
	if err != nil {
		return err
	}

	defer transport.Close()

	_, err = io.Copy(transport, os.Stdin)
	if err != nil {
		return err
	}

	// This process owns one mount. Either EOF terminates both pumps, including
	// a blocking /dev/fuse read when the host disconnects.
	done := make(chan error, 2)

	go func() {
		done <- forwardFuseRequests(fuseDeviceFD, transport)
	}()

	go func() {
		done <- forwardFuseReplies(fuseDeviceFD, transport, ready)
	}()

	err = <-done

	unix.Shutdown(int(transport.Fd()), unix.SHUT_RDWR)

	return err
}

func forwardFuseRequests(device int, transport *os.File) error {
	frame := make([]byte, fuseFrameSize)

	for {
		count, err := unix.Read(device, frame)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ENOENT) {
			continue
		}

		if errors.Is(err, unix.ENODEV) {
			return nil
		}

		if err != nil {
			return err
		}

		_, err = transport.Write(frame[:count])
		if err != nil {
			return err
		}
	}
}

func forwardFuseReplies(device int, transport *os.File, ready *os.File) error {
	reader := bufio.NewReader(transport)
	frame := make([]byte, fuseFrameSize)

	for {
		_, err := io.ReadFull(reader, frame[:16])
		if err != nil {
			return err
		}

		size := binary.NativeEndian.Uint32(frame)
		if size < 16 || size > fuseFrameSize {
			return errors.New("invalid FUSE reply size")
		}

		_, err = io.ReadFull(reader, frame[16:size])
		if err != nil {
			return err
		}

		// /dev/fuse needs a single write, even for a header-only error.
		count, err := unix.Write(device, frame[:size])

		for errors.Is(err, unix.EINTR) {
			count, err = unix.Write(device, frame[:size])
		}

		if errors.Is(err, unix.ENOENT) {
			continue // Interrupted request.
		}

		if err != nil {
			return err
		}

		if count != int(size) {
			return io.ErrShortWrite
		}

		if ready != nil {
			if binary.NativeEndian.Uint32(frame[4:]) != 0 {
				return errors.New("FUSE init rejected")
			}

			_, err = io.WriteString(ready, "ready\n")
			if err != nil {
				return err
			}

			ready.Close()
			ready = nil
		}
	}
}
