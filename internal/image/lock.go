package image

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var ErrBusy = errors.New("in use by another contain operation")

func Lock(directory string) (*os.File, error) {
	name := filepath.Base(directory)
	locks := filepath.Join(filepath.Dir(directory), ".locks")

	err := os.MkdirAll(locks, 0700)
	if err != nil {
		return nil, fmt.Errorf("prepare image locks: %w", err)
	}

	// Keep lock files outside images and never unlink them: removal and recreation
	// must use the same OS lock, even while another process has the file open.
	file, err := os.OpenFile(filepath.Join(locks, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open image %q lock: %w", name, err)
	}

	locked, err := TryLock(file)
	if err != nil {
		file.Close()

		return nil, fmt.Errorf("lock image %q: %w", name, err)
	}

	if !locked {
		file.Close()

		return nil, fmt.Errorf("image %q is %w; stop it before continuing", name, ErrBusy)
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()

		return nil, err
	}

	if info.Size() != 0 {
		file.Close()

		return nil, fmt.Errorf("FUSE worker shutdown could not be confirmed for image %q; verify all FUSE workers have exited, then clear the contents of %s before retrying", name, file.Name())
	}

	return file, nil
}
