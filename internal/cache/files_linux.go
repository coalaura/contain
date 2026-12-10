package cache

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type tree struct {
	Bytes    uint64
	Used     int64
	Modified int64
	Inode    uint64
}

func openStore(directory string) (*os.File, error) {
	root, err := os.Open("/")
	if err != nil {
		return nil, err
	}

	defer root.Close()

	return openDirectory(root, strings.TrimPrefix(directory, "/"))
}

func openDirectory(parent *os.File, name string) (*os.File, error) {
	// Avoid refreshing directory atimes while measuring Cargo and Zig caches.
	flags := uint64(unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOATIME)

	return openRelative(parent, name, flags)
}

func openRelative(parent *os.File, name string, flags uint64) (*os.File, error) {
	// All traversal, including deletion, stays on the guest filesystem and rejects
	// symlink components. A host share or bind mount must never become a cache.
	how := unix.OpenHow{
		Flags:   flags,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	}

	if flags&unix.O_CREAT != 0 {
		how.Mode = 0600
	}

	descriptor, err := unix.Openat2(int(parent.Fd()), name, &how)
	if err != nil {
		return nil, fmt.Errorf("open cache entry %s: %w", name, err)
	}

	return os.NewFile(uintptr(descriptor), name), nil
}

func statEntry(parent *os.File, name string) (unix.Stat_t, error) {
	var info unix.Stat_t

	file, err := openRelative(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	if err != nil {
		return info, err
	}

	defer file.Close()

	err = unix.Fstat(int(file.Fd()), &info)
	return info, err
}

func readDirectory(parent *os.File, name string) ([]os.DirEntry, error) {
	directory, err := openDirectory(parent, name)
	if err != nil {
		return nil, err
	}

	defer directory.Close()

	return directory.ReadDir(-1)
}

func measure(parent *os.File, name string) (tree, error) {
	info, err := statEntry(parent, name)
	if err != nil {
		return tree{}, err
	}

	kind := info.Mode & unix.S_IFMT
	if kind != unix.S_IFREG && kind != unix.S_IFDIR && kind != unix.S_IFLNK {
		return tree{}, fmt.Errorf("cache entry %s is not a regular file or directory", name)
	}

	result := tree{
		Bytes:    uint64(info.Blocks) * 512,
		Used:     max(info.Atim.Nano(), info.Mtim.Nano(), info.Ctim.Nano()),
		Modified: info.Mtim.Nano(),
		Inode:    info.Ino,
	}

	if kind != unix.S_IFDIR {
		return result, nil
	}

	directory, err := openDirectory(parent, name)
	if err != nil {
		return tree{}, err
	}

	defer directory.Close()

	entries, err := directory.ReadDir(-1)
	if err != nil {
		return tree{}, err
	}

	for _, entry := range entries {
		child, childErr := measure(directory, entry.Name())
		if errors.Is(childErr, os.ErrNotExist) {
			continue
		}

		if childErr != nil {
			return tree{}, childErr
		}

		result.Bytes += child.Bytes
		result.Used = max(result.Used, child.Used)
	}

	return result, nil
}

func removeEntry(root *os.File, name string) error {
	directory, err := openDirectory(root, path.Dir(name))
	if err != nil {
		return err
	}

	defer directory.Close()

	return removeChild(directory, path.Base(name))
}

func removeChild(parent *os.File, name string) error {
	info, err := statEntry(parent, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if info.Mode&unix.S_IFMT == unix.S_IFREG || info.Mode&unix.S_IFMT == unix.S_IFLNK {
		return unix.Unlinkat(int(parent.Fd()), name, 0)
	}

	if info.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("refusing to remove non-regular cache entry %s", name)
	}

	directory, err := openDirectory(parent, name)
	if err != nil {
		return err
	}

	defer directory.Close()

	entries, err := directory.ReadDir(-1)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		err = removeChild(directory, entry.Name())
		if err != nil {
			return err
		}
	}

	return unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}

func oldEnough(used int64, now time.Time) bool {
	// Go only refreshes last-use mtimes hourly and requires a one-day grace
	// period for concurrent builds. Use the same conservative floor for Cargo.
	return used < now.Add(-25*time.Hour).UnixNano()
}
