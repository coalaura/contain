package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

var workspaceRoots = [...]string{"/workspace", "/projects"}

func setupSessionMounts(request *sessionwire.Frame, relays map[int]string) (result error) {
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

	err = mountGuestTemporary(request.Tmp)
	if err != nil {
		return err
	}

	for _, root := range workspaceRoots {
		if !needsWorkspaceMount(request, root) {
			continue
		}

		operation = "private " + root

		err = mountWorkspace(root, request.Snapshots)
		if err != nil {
			return err
		}
	}

	// FUSE relays need the initial network namespace for VSOCK and /dev/fuse.
	operation = "session shares"

	err = mountSessionShares(request.Mounts, relays)
	if err != nil {
		return err
	}

	operation = "private network"

	pid, err := startGuestNetwork(request.Network, true)
	if err != nil {
		return err
	}

	if pid != 0 {
		relays[pid] = "network relay"
	}

	// Keep the runtime archive open across detaching the boot /run.
	var gpu *os.File

	if request.GPU {
		operation = "open Vulkan runtime"

		gpu, err = os.Open("/run/initdc-gpu.tar.gz")
		if err != nil {
			return err
		}

		defer gpu.Close()
	}

	operation = "private /run"

	err = replaceSessionMount("/run", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755,size=256m")
	if err != nil {
		return err
	}

	err = os.MkdirAll("/run/user/0", 0700)
	if err != nil {
		return err
	}

	if gpu != nil {
		operation = "install Vulkan runtime"

		err = os.Mkdir("/run/gpu", 0755)
		if err != nil {
			return err
		}

		err = extractRuntime(gpu, "/run/gpu")
		if err != nil {
			return err
		}
	}

	operation = "prepare device source"

	err = os.MkdirAll("/run/hostdev", 0700)
	if err != nil {
		return err
	}

	// Keep the device nodes available across the detach, without inheriting devpts or shm.
	err = unix.Mount("/dev", "/run/hostdev", "", unix.MS_BIND, "")
	if err != nil {
		return err
	}

	operation = "private /dev"

	err = replaceSessionMount("/dev", "tmpfs", unix.MS_NOSUID, "mode=755,size=16m")
	if err != nil {
		return err
	}

	devices := []string{"null", "zero", "full", "random", "urandom", "tty"}

	if request.GPU {
		operation = "mount GPU render node"

		err = os.Mkdir("/dev/dri", 0755)
		if err != nil {
			return err
		}

		devices = append(devices, "dri/renderD128")
	}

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

	err = os.Remove("/run/hostdev")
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

	err = replaceSessionMount("/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	if err != nil {
		return err
	}

	// sysfs selects the visible network interfaces at mount time.
	operation = "readonly /sys"

	err = replaceSessionMount("/sys", "sysfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	if err != nil {
		return err
	}

	readonly := []string{"/proc/sys", "/proc/sysrq-trigger"}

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

func replaceSessionMount(target, filesystem string, flags uintptr, data string) error {
	// Boot may have stacked mounts. Detach each tree in our private namespace
	// until the underlying directory is reached. Open relay descriptors stay valid.
	for {
		err := detachMount(target)
		if errors.Is(err, unix.EINVAL) {
			break
		}

		if err != nil {
			return fmt.Errorf("detach inherited mount: %w", err)
		}
	}

	return unix.Mount(filesystem, target, filesystem, flags, data)
}

func usesWorkspaceRoot(request *sessionwire.Frame, root string) bool {
	for index := range request.Mounts {
		if pathutil.GuestWithin(request.Mounts[index].Path, root) {
			return true
		}
	}

	for _, target := range request.Snapshots {
		if pathutil.GuestWithin(target, root) {
			return true
		}
	}

	return false
}

func needsWorkspaceMount(request *sessionwire.Frame, root string) bool {
	if usesWorkspaceRoot(request, root) {
		return true
	}

	// Keep old snapshots and other disk contents hidden even in plain sessions.
	directory, err := os.OpenFile(root, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}

	defer directory.Close()

	_, err = directory.Readdirnames(1)
	return !errors.Is(err, io.EOF)
}

func cleanWorkspaceRoots() {
	// Before any sessions start, discard empty mountpoints left by earlier boots.
	for _, root := range workspaceRoots {
		_ = unix.Rmdir(root)
	}
}

func mountWorkspace(directory string, snapshots []string) error {
	root, err := prepareMountpoint(directory)
	if err != nil {
		return err
	}

	defer root.Close()

	err = unix.Mount("tmpfs", root.Name(), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755,size=256m")
	if err != nil {
		return err
	}

	// Only explicit snapshot destinations may reach through to the guest disk.
	for _, target := range snapshots {
		relative, within := strings.CutPrefix(target, directory+"/")
		if !within {
			continue
		}

		err = bindWorkspaceSnapshot(root, target, relative)
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", target, err)
		}
	}

	return nil
}

func bindWorkspaceSnapshot(root *os.File, target, relative string) error {
	if path.Clean(target) != target {
		return errors.New("invalid workspace snapshot path")
	}

	source, err := unix.Openat2(int(root.Fd()), relative, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})

	if err != nil {
		return err
	}

	defer unix.Close(source)

	var info unix.Stat_t

	err = unix.Fstat(source, &info)
	if err != nil {
		return err
	}

	switch info.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		err = os.MkdirAll(target, 0755)
	case unix.S_IFREG:
		err = os.MkdirAll(path.Dir(target), 0755)
		if err == nil {
			err = os.WriteFile(target, nil, 0600)
		}
	default:
		return errors.New("expected a file or directory")
	}

	if err != nil {
		return err
	}

	return unix.Mount(fmt.Sprintf("/proc/self/fd/%d", source), target, "", unix.MS_BIND, "")
}

func mountSessionShares(mounts []sessionwire.Mount, relays map[int]string) (result error) {
	mounted := 0

	defer func() {
		// Only undo completed mounts, children first while their parents are live.
		for result != nil && mounted > 0 {
			mounted--
			result = errors.Join(result, detachMount(mounts[mounted].Path))
		}
	}()

	for index := range mounts {
		share := &mounts[index]

		err := mountSessionShare(share, relays)
		if err != nil {
			return fmt.Errorf("mount %s: %w", share.Path, err)
		}

		mounted++

		if share.Path == "/tmp" {
			err = os.Chmod("/tmp", 0777|os.ModeSticky)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func mountSessionShare(share *sessionwire.Mount, relays map[int]string) error {
	resolved, err := pathutil.Guest(share.Path)
	if err != nil || resolved != share.Path {
		return errors.New("invalid session mount path")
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

	if share.FuseToken != "" {
		return mountFuse(share, target.Name(), flags, relays)
	}

	rescanErr := waitForVirtioFS(share.PCIBus, func() bool {
		err = unix.Mount(share.Tag, target.Name(), "virtiofs", flags, "")
		return err == nil
	})

	return errors.Join(err, rescanErr)
}

func detachMount(target string) error {
	return unix.Unmount(target, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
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
