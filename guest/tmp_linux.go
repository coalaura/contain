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

	directory, err := os.MkdirTemp(guestTemporaryRoot, "session-")
	if err != nil {
		return err
	}

	err = os.Chmod(directory, 0777|os.ModeSticky)
	if err != nil {
		return errors.Join(err, os.RemoveAll(directory))
	}

	temporary.Directory = directory

	return nil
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

		return unix.Mount("", "/tmp", "", unix.MS_BIND|unix.MS_REMOUNT|flags, "")
	case "host":
		// Shared sessions attach /tmp along with their other virtiofs mounts.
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

	var temporary sessionwire.Temporary

	err = json.Unmarshal(data, &temporary)
	if err != nil {
		return err
	}

	err = prepareGuestTemporaryRoot()
	if err != nil {
		return err
	}

	err = prepareGuestTemporary(&temporary)
	if err != nil {
		return err
	}

	err = mountGuestTemporary(temporary)
	if err != nil {
		return err
	}

	if temporary.Backing == "host" {
		err = unix.Mount("contain_tmp", "/tmp", "virtiofs", unix.MS_NOSUID|unix.MS_NODEV, "")
		if err != nil {
			return err
		}

		return os.Chmod("/tmp", 0777|os.ModeSticky)
	}

	return nil
}
