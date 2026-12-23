package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

// Match OpenVMM's 256 pages of data plus room for the FUSE headers.
const fuseFrameSize = 257 * 4096

func runFuseHelper(serving bool, path, mode string) error {
	if !serving {
		return startGuestService("--serve-fuse", path, mode)
	}

	ready := os.NewFile(3, "ready")
	defer ready.Close()

	err := serveFuse(ready, path, mode)
	if err != nil {
		fmt.Fprintln(ready, err)
	}

	return err
}

func serveFuse(ready *os.File, path, mode string) error {
	exec.Command("modprobe", "fuse").Run()

	device, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	defer unix.Close(device)

	// Each pump has a dedicated goroutine. Blocking I/O avoids waiting on
	// the Go poller each time a large request exhausts the VSOCK credits.
	transport, err := connectGuestVSOCK(1025, true)
	if err != nil {
		return err
	}

	defer transport.Close()

	flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)

	if mode == "ro" {
		flags |= unix.MS_RDONLY
	}

	options := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,allow_other,default_permissions", device)

	err = unix.Mount("contain_fuse", path, "fuse", flags, options)
	if err != nil {
		return err
	}

	// This process owns one mount. Either EOF terminates both pumps, including
	// a blocking /dev/fuse read when the host disconnects.
	done := make(chan error, 2)

	go func() {
		done <- forwardFuseRequests(device, transport)
	}()

	go func() {
		done <- forwardFuseReplies(device, transport, ready)
	}()

	return <-done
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
