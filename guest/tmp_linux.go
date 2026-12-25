package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"

	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

const guestTemporaryMarker = "user.contain.tmp"

func cleanGuestTemporary() error {
	// Older images kept all session directories under /var/lib/contain-tmp.
	parent, err := prepareMountpoint(path.Dir(pathutil.LegacyGuestTemporary))
	if err != nil {
		return err
	}

	defer parent.Close()

	err = os.RemoveAll(parent.Name() + "/" + path.Base(pathutil.LegacyGuestTemporary))
	if err != nil {
		return err
	}

	// Run once before accepting sessions, even when machine.clean is disabled.
	root, err := prepareMountpoint(path.Dir(pathutil.GuestTemporary))
	if err != nil {
		return err
	}

	defer root.Close()

	directory := root.Name() + "/" + path.Base(pathutil.GuestTemporary)

	err = removeGuestTemporary(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = os.Mkdir(directory, 0700)
	if err != nil {
		return err
	}

	// An inode marker survives interrupted recursive cleanup until the last entry is gone.
	return unix.Lsetxattr(directory, guestTemporaryMarker, []byte{1}, unix.XATTR_CREATE)
}

func removeGuestTemporary(directory string) error {
	var info unix.Stat_t

	err := unix.Lstat(directory, &info)
	if err != nil {
		return err
	}

	if info.Uid != 0 || info.Mode != unix.S_IFDIR|0700 {
		return errors.New("expected a private root-owned guest temporary directory")
	}

	// Empty directories can predate the marker or be left by interrupted setup.
	err = unix.Rmdir(directory)
	if !errors.Is(err, unix.ENOTEMPTY) {
		return err
	}

	var marker [1]byte

	count, err := unix.Lgetxattr(directory, guestTemporaryMarker, marker[:])
	if err != nil || count != 1 || marker[0] != 1 {
		return fmt.Errorf("refusing to remove unrecognized guest temporary directory %s", pathutil.GuestTemporary)
	}

	return os.RemoveAll(directory)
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
	temporary.Directory, err = os.MkdirTemp(pathutil.GuestTemporary, "session-")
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
