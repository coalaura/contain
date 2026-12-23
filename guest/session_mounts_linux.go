package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

func setupSessionMounts(mounts []sessionwire.Mount, temporary sessionwire.Temporary) (result error) {
	operation := "private mount propagation"

	defer func() {
		if result != nil {
			result = fmt.Errorf("%s: %w", operation, result)
		}
	}()

	err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, "")
	if err != nil {
		return err
	}

	operation = "private /tmp"

	err = mountGuestTemporary(temporary)
	if err != nil {
		return err
	}

	// FUSE relays need /dev/fuse before the private device tree hides it.
	operation = "session shares"

	err = mountSessionShares(mounts)
	if err != nil {
		return err
	}

	// Hide the broker's backing directories from every session, including those
	// using memory or host storage. The current session retains its /tmp bind.
	operation = "hide temporary storage"

	err = unix.Mount("tmpfs", guestTemporaryRoot, "tmpfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=000,size=4k")
	if err != nil {
		return err
	}

	operation = "private /run"

	err = unix.Mount("tmpfs", "/run", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755,size=256m")
	if err != nil {
		return err
	}

	operation = "prepare device source"

	err = os.MkdirAll("/run/hostdev", 0700)
	if err != nil {
		return err
	}

	err = unix.Mount("/dev", "/run/hostdev", "", unix.MS_BIND, "")
	if err != nil {
		return err
	}

	operation = "private /dev"

	err = unix.Mount("tmpfs", "/dev", "tmpfs", unix.MS_NOSUID, "mode=755,size=16m")
	if err != nil {
		return err
	}

	devices := []string{"null", "zero", "full", "random", "urandom", "tty"}

	for _, name := range devices {
		operation = "device " + name

		err = os.WriteFile("/dev/"+name, nil, 0600)
		if err != nil {
			return err
		}

		err = unix.Mount("/run/hostdev/"+name, "/dev/"+name, "", unix.MS_BIND, "")
		if err != nil {
			return err
		}
	}

	operation = "release device source"

	err = unix.Unmount("/run/hostdev", 0)
	if err != nil {
		return err
	}

	operation = "private PTYs"

	err = os.Mkdir("/dev/pts", 0755)
	if err != nil {
		return err
	}

	err = unix.Mount("devpts", "/dev/pts", "devpts", unix.MS_NOSUID|unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620")
	if err != nil {
		return err
	}

	err = os.Symlink("pts/ptmx", "/dev/ptmx")
	if err != nil {
		return err
	}

	err = os.Mkdir("/dev/shm", 01777)
	if err != nil {
		return err
	}

	err = unix.Mount("tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777,size=256m")
	if err != nil {
		return err
	}

	links := map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"}

	for name, target := range links {
		err = os.Symlink(target, "/dev/"+name)
		if err != nil {
			return err
		}
	}

	operation = "private /proc"

	err = unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	if err != nil {
		return err
	}

	readonly := []string{"/sys", "/proc/sys", "/proc/sysrq-trigger"}

	for _, target := range readonly {
		operation = "readonly " + target

		_, err = os.Lstat(target)
		if target == "/proc/sysrq-trigger" && errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return err
		}

		err = unix.Mount(target, target, "", unix.MS_BIND|unix.MS_REC, "")
		if err != nil {
			return err
		}

		err = unix.MountSetattr(unix.AT_FDCWD, target, unix.AT_RECURSIVE, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC})
		if err != nil {
			return err
		}
	}

	return nil
}

func mountSessionShares(mounts []sessionwire.Mount) error {
	for index := range mounts {
		share := &mounts[index]

		err := mountSessionShare(share)
		if err != nil {
			return fmt.Errorf("mount %s: %w", share.Path, err)
		}

		if share.Path == "/tmp" {
			err = os.Chmod("/tmp", 0777|os.ModeSticky)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func mountSessionShare(share *sessionwire.Mount) error {
	if !path.IsAbs(share.Path) || path.Clean(share.Path) != share.Path {
		return errors.New("invalid session mount path")
	}

	if share.FuseToken != "" {
		return mountFuse(share)
	}

	target, err := prepareMountpoint(share.Path)
	if err != nil {
		return err
	}

	defer target.Close()

	flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)

	if share.Readonly {
		flags |= unix.MS_RDONLY
	}

	deadline := time.Now().Add(10 * time.Second)

	for {
		err = unix.Mount(share.Tag, target.Name(), "virtiofs", flags, "")
		if err == nil || time.Now().After(deadline) {
			return err
		}

		time.Sleep(100 * time.Millisecond)
	}
}

func prepareMountpoint(target string) (*os.File, error) {
	descriptor, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	// Walk directory descriptors without following symlinks, including during
	// concurrent replacement. Keep the final inode pinned until mount completes.
	for component := range strings.SplitSeq(strings.TrimPrefix(target, "/"), "/") {
		next, openErr := unix.Openat(descriptor, component, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(openErr, unix.ENOENT) {
			mkdirErr := unix.Mkdirat(descriptor, component, 0755)
			if mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				unix.Close(descriptor)

				return nil, mkdirErr
			}

			next, openErr = unix.Openat(descriptor, component, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}

		unix.Close(descriptor)

		if openErr != nil {
			return nil, fmt.Errorf("mount path %s component %s must be a non-symlink directory: %w", target, component, openErr)
		}

		descriptor = next
	}

	return os.NewFile(uintptr(descriptor), fmt.Sprintf("/proc/self/fd/%d", descriptor)), nil
}
