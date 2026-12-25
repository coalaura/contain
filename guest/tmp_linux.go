package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

const guestTemporaryRoot = "/var/lib/contain-tmp"

func prepareGuestTemporaryRoot() error {
	root, err := prepareMountpoint(guestTemporaryRoot)
	if err != nil {
		return err
	}

	root.Close()

	err = os.RemoveAll(guestTemporaryRoot)
	if err != nil {
		return err
	}

	return os.Mkdir(guestTemporaryRoot, 0700)
}

func prepareGuestTemporary(temporary *sessionwire.Temporary) error {
	if temporary.Backing != "guest" {
		return nil
	}

	var err error

	temporary.Directory, err = os.MkdirTemp(guestTemporaryRoot, "session-")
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

	err = prepareGuestTemporaryRoot()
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
