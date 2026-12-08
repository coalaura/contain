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

func setupSessionMounts(mounts []sessionwire.Mount) (result error) {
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

	private := []string{"/tmp", "/run"}

	for _, directory := range private {
		operation = "private " + directory
		options := "mode=1777,size=256m"

		if directory == "/run" {
			options = "mode=0755,size=256m"
		}

		err = unix.Mount("tmpfs", directory, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, options)
		if err != nil {
			return err
		}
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

	operation = "prepare mountpoint source"

	err = os.Mkdir("/run/root", 0700)
	if err != nil {
		return err
	}

	// Non-recursive: this is only the shared ext4 tree, never another namespace's
	// mounts. Parent scaffolds preserve existing entries with bind mounts, while
	// missing mountpoints live in tmpfs and cannot mutate another session's files.
	err = unix.Mount("/", "/run/root", "", unix.MS_BIND, "")
	if err != nil {
		return err
	}

	grafted := make(map[string]bool, len(mounts)*2)

	for index := range mounts {
		share := &mounts[index]
		operation = "prepare " + share.Path

		if !path.IsAbs(share.Path) || path.Clean(share.Path) != share.Path {
			return errors.New("invalid session mount path")
		}

		covered := false

		for previous := range index {
			if strings.HasPrefix(share.Path, mounts[previous].Path+"/") {
				covered = true

				break
			}
		}

		if !covered {
			err = scaffoldMountpoint(share.Path, grafted)
			if err != nil {
				return err
			}
		}

		err = checkMountDirectories(share.Path)
		if err != nil {
			return err
		}

		flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)

		if share.Readonly {
			flags |= unix.MS_RDONLY
		}

		deadline := time.Now().Add(10 * time.Second)

		for {
			err = unix.Mount(share.Tag, share.Path, "virtiofs", flags, "")
			if err == nil || time.Now().After(deadline) {
				break
			}

			time.Sleep(100 * time.Millisecond)
		}

		if err != nil {
			return fmt.Errorf("mount %s: %w", share.Path, err)
		}
	}

	operation = "release mountpoint source"

	return unix.Unmount("/run/root", 0)
}

func scaffoldMountpoint(target string, grafted map[string]bool) error {
	parent := path.Dir(target)

	info, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		err = scaffoldMountpoint(parent, grafted)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("mount parent %s is not a directory", parent)
	}

	if !grafted[parent] {
		if parent == "/" || parent == "/root" {
			return fmt.Errorf("missing prepared mount root for %s", target)
		}

		err = graftDirectory(parent)
		if err != nil {
			return err
		}

		grafted[parent] = true
	}

	return os.MkdirAll(target, 0755)
}

func graftDirectory(directory string) error {
	source := "/run/root" + directory

	entries, err := os.ReadDir(source)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = unix.Mount("tmpfs", directory, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=755,size=16m")
	if err != nil {
		return err
	}

	for _, entry := range entries {
		original := path.Join(source, entry.Name())
		target := path.Join(directory, entry.Name())

		if entry.Type()&os.ModeSymlink != 0 {
			link, readErr := os.Readlink(original)
			if readErr != nil {
				return readErr
			}

			err = os.Symlink(link, target)
		} else if entry.IsDir() {
			err = os.Mkdir(target, 0755)
		} else {
			err = os.WriteFile(target, nil, 0600)
		}

		if err != nil {
			return err
		}

		if entry.Type()&os.ModeSymlink == 0 {
			err = unix.Mount(original, target, "", unix.MS_BIND, "")
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func checkMountDirectories(target string) error {
	current := "/"

	for component := range strings.SplitSeq(strings.TrimPrefix(target, "/"), "/") {
		current = path.Join(current, component)

		info, err := os.Lstat(current)
		if err != nil {
			return err
		}

		if !info.IsDir() {
			return fmt.Errorf("mount path %s contains a symlink or non-directory", current)
		}
	}

	return nil
}
