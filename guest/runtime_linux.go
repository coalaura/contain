package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

// Only the broker writes this directory. Publish complete trees by rename
// from the same tmpfs, outside the subtree visible to existing sessions.
const (
	runtimeRoot = "/run/initdc-runtime"
	gpuArchive  = "/run/initdc-gpu.tar.gz"
)

// Never wait for a desktop transfer under the broker's session lock.
// Concurrent viewers share the first successful unpack. Failures are retryable.
type desktopCache struct {
	mu    sync.Mutex
	ready bool
}

func (cache *desktopCache) ensure(endpoint sessionwire.Network) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.ready {
		return nil
	}

	socket, err := dialDesktop(endpoint)
	if err != nil {
		return err
	}

	defer socket.Close()

	err = socket.SetDeadline(time.Now().Add(40 * time.Second))
	if err != nil {
		return err
	}

	archive, err := receiveDesktop(socket, sessionwire.DesktopCache)
	if err != nil {
		return err
	}

	err = publishRuntime("desktop", archive)
	response := sessionwire.Frame{Kind: "cached"}

	if err != nil {
		response = sessionwire.Frame{Kind: "error", Error: err.Error()}
	} else {
		cache.ready = true
	}

	writer := sessionwire.Writer{Output: socket}
	return errors.Join(err, writer.Write(response))
}

func publishRuntime(name string, input io.Reader) error {
	stage, err := os.MkdirTemp("/run", "unpack-")
	if err != nil {
		return err
	}

	defer os.RemoveAll(stage)

	err = extractRuntime(input, stage)
	if err != nil {
		return err
	}

	// MkdirTemp creates a 0700 directory. Keep public graphics libraries
	// accessible to clients that drop privileges after startup.
	err = os.Chmod(stage, 0755)
	if err != nil {
		return err
	}

	return os.Rename(stage, runtimeRoot+"/"+name)
}

func prepareRuntimes() error {
	err := os.Mkdir(runtimeRoot, 0755)
	if err != nil {
		return err
	}

	gpu, err := os.Open(gpuArchive)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	defer gpu.Close()

	err = publishRuntime("gpu", gpu)
	if err != nil {
		return fmt.Errorf("unpack Vulkan runtime: %w", err)
	}

	return os.Remove(gpuArchive)
}

// Clone only the runtime directory before detaching the boot /run. The
// read-only clone also sees a desktop published after this session started.
func cloneRuntimes() (int, error) {
	fd, err := unix.OpenTree(unix.AT_FDCWD, runtimeRoot, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return -1, err
	}

	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV}

	err = unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &attr)
	if err != nil {
		unix.Close(fd)

		return -1, err
	}

	return fd, nil
}

func mountRuntimes(fd int, gpu bool) error {
	err := os.Mkdir(runtimeRoot, 0755)
	if err != nil {
		return err
	}

	err = unix.MoveMount(fd, "", unix.AT_FDCWD, runtimeRoot, unix.MOVE_MOUNT_F_EMPTY_PATH)
	if err != nil {
		return err
	}

	if !gpu {
		return nil
	}

	_, err = os.Stat(runtimeRoot + "/gpu/gfxstream.json")
	if err != nil {
		return err
	}

	return os.Symlink(runtimeRoot+"/gpu", "/run/gpu")
}
