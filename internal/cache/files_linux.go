package cache

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

type guestRoot struct {
	file *os.File
}

func (root guestRoot) ReadDir(name string, _ os.DirEntry) ([]os.DirEntry, error) {
	return readDirectory(root.file, name)
}

func (root guestRoot) Measure(name string, _ os.DirEntry) (State, error) {
	return measure(root.file, name)
}

func (root guestRoot) Remove(name string) error {
	return removeEntry(root.file, name)
}

func Capacity() (uint64, error) {
	var status unix.Statfs_t

	err := unix.Statfs("/", &status)
	if err != nil {
		return 0, err
	}

	return status.Blocks * uint64(status.Bsize), nil
}

func Clean(store Store, capacity uint64, mode Mode) (Result, error) {
	result := Result{Type: store.Name}

	_, target, err := store.Policy.Limits(capacity)
	if err != nil {
		return result, err
	}

	result.Target = target

	if store.Name == "zig" && mode == Runtime {
		return result, nil
	}

	root, err := openStore(store.Path)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}

	if err != nil {
		return result, err
	}

	defer root.Close()

	if store.Name == "rust" {
		locks, lockErr := lockCargo(root)
		if errors.Is(lockErr, unix.EWOULDBLOCK) {
			result.Deferred = "Cargo cache is in use"

			return result, nil
		}

		if lockErr != nil {
			return result, lockErr
		}

		defer closeLocks(locks)
	}

	return CleanRoot(guestRoot{file: root}, store, capacity, mode)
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

func measure(parent *os.File, name string) (State, error) {
	info, err := statEntry(parent, name)
	if err != nil {
		return State{}, err
	}

	kind := info.Mode & unix.S_IFMT
	if kind != unix.S_IFREG && kind != unix.S_IFDIR && kind != unix.S_IFLNK {
		return State{}, fmt.Errorf("cache entry %s is not a regular file or directory", name)
	}

	result := State{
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
		return State{}, err
	}

	defer directory.Close()

	entries, err := directory.ReadDir(-1)
	if err != nil {
		return State{}, err
	}

	for _, entry := range entries {
		child, childErr := measure(directory, entry.Name())
		if errors.Is(childErr, os.ErrNotExist) {
			continue
		}

		if childErr != nil {
			return State{}, childErr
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

func lockCargo(root *os.File) ([]*os.File, error) {
	locks := make([]*os.File, 0, 2)

	// This is Cargo's MutateExclusive protocol: mutation first, downloads second.
	// Never wait for a build or download, and keep both locks through deletion.
	names := [...]string{".package-cache-mutate", ".package-cache"}

	for _, name := range names {
		file, err := openRelative(root, name, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW)
		if err != nil {
			closeLocks(locks)

			return nil, err
		}

		locks = append(locks, file)

		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err != nil {
			closeLocks(locks)

			return nil, err
		}
	}

	return locks, nil
}

func closeLocks(locks []*os.File) {
	for _, lock := range locks {
		lock.Close()
	}
}
