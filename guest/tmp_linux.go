package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

const guestTemporaryPrefix = ".contain-tmp-"

func cleanGuestTemporary() error {
	// Older images kept all session directories under /var/lib/contain-tmp.
	parent, err := prepareMountpoint("/var/lib")
	if err != nil {
		return err
	}

	defer parent.Close()

	err = os.RemoveAll(parent.Name() + "/contain-tmp")
	if err != nil {
		return err
	}

	// Run once before accepting sessions, even when machine.clean is disabled.
	root, err := prepareMountpoint("/tmp")
	if err != nil {
		return err
	}

	defer root.Close()

	entries, err := os.ReadDir(root.Name())
	if err != nil {
		return err
	}

	for _, entry := range entries {
		suffix, match := strings.CutPrefix(entry.Name(), guestTemporaryPrefix)
		if !match || !entry.IsDir() {
			continue
		}

		// MkdirTemp appends a decimal uint32. Leave similarly named entries alone.
		_, err = strconv.ParseUint(suffix, 10, 32)
		if err != nil {
			continue
		}

		err = os.RemoveAll(root.Name() + "/" + entry.Name())
		if err != nil {
			return err
		}
	}

	return nil
}

func prepareGuestTemporary(temporary *sessionwire.Temporary) error {
	if temporary.Backing != "guest" {
		return nil
	}

	// Alpine normally keeps /tmp on the root disk. Never silently use RAM for guest storage.
	var filesystem unix.Statfs_t

	err := unix.Statfs("/tmp", &filesystem)
	if err != nil {
		return err
	}

	if filesystem.Type == unix.TMPFS_MAGIC || filesystem.Type == unix.RAMFS_MAGIC {
		return errors.New("guest temporary storage requires a disk-backed /tmp")
	}

	// The private /tmp mount hides all session directories in the broker's /tmp.
	temporary.Directory, err = os.MkdirTemp("/tmp", guestTemporaryPrefix)
	if err != nil {
		return err
	}

	return os.Chmod(temporary.Directory, 0777|os.ModeSticky)
}

func mountGuestTemporary(temporary sessionwire.Temporary) error {
	target, err := prepareMountpoint("/tmp")
	if err != nil {
		return err
	}

	defer target.Close()

	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)

	switch temporary.Backing {
	case "memory":
		if temporary.Size == 0 {
			return errors.New("memory-backed /tmp requires a positive size")
		}

		return unix.Mount("tmpfs", target.Name(), "tmpfs", flags, "mode=1777,size="+strconv.FormatUint(temporary.Size, 10))
	case "guest":
		source, openErr := prepareMountpoint(temporary.Directory)
		if openErr != nil {
			return openErr
		}

		defer source.Close()

		err = unix.Mount(source.Name(), target.Name(), "", unix.MS_BIND, "")
		if err != nil {
			return err
		}

		err = unix.Mount("", "/tmp", "", unix.MS_BIND|unix.MS_REMOUNT|flags, "")
		if err != nil {
			return errors.Join(err, detachMount("/tmp"))
		}

		return nil
	case "host":
		// Host-backed /tmp is attached along with the other shares.
		return nil
	default:
		return fmt.Errorf("invalid temporary storage backing %q", temporary.Backing)
	}
}

func setupTemporaryGuest() error {
	data, err := os.ReadFile("/run/contain-tmp.json")
	if err != nil {
		return err
	}

	var request sessionwire.Frame

	err = json.Unmarshal(data, &request)
	if err != nil {
		return err
	}

	if len(request.Mounts) > 0 {
		err = os.MkdirAll("/projects", 0755)
		if err != nil {
			return err
		}
	}

	temporary := request.Tmp

	err = cleanGuestTemporary()
	if err != nil {
		return err
	}

	err = prepareGuestTemporary(&temporary)
	if err != nil {
		if temporary.Directory != "" {
			return errors.Join(err, os.RemoveAll(temporary.Directory))
		}

		return err
	}

	err = mountGuestTemporary(temporary)
	if err != nil {
		return err
	}

	err = mountSessionShares(request.Mounts, nil)
	if err != nil && temporary.Backing != "host" {
		return errors.Join(err, detachMount("/tmp"))
	}

	return err
}
