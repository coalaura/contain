package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/coalaura/contain/internal/sessionwire"
)

type hostTemporary struct {
	mutex     sync.Mutex
	directory string
	manifest  string
	closed    bool
}

func (temporary *hostTemporary) create() (string, error) {
	temporary.mutex.Lock()
	defer temporary.mutex.Unlock()

	if temporary.closed || temporary.directory == "" {
		return "", errors.New("host temporary storage is unavailable")
	}

	directory, err := os.MkdirTemp(temporary.directory, pathutil.TemporaryPrefix)
	if err != nil {
		return "", err
	}

	return directory, nil
}

func (temporary *hostTemporary) remove(directory string) error {
	temporary.mutex.Lock()
	defer temporary.mutex.Unlock()

	if temporary.closed || directory == "" {
		return nil
	}

	return removeTemporaryDirectory(directory)
}

func (temporary *hostTemporary) close() error {
	temporary.mutex.Lock()
	defer temporary.mutex.Unlock()

	temporary.closed = true

	return clearHostTemporary(temporary.manifest)
}

func prepareHostTemporary() (*hostTemporary, error) {
	manifest := filepath.Join(config.Machine.Directory, "contain-tmp.json")

	// The caller holds the image lock and has confirmed the previous VM is gone.
	err := clearHostTemporary(manifest)
	if err != nil {
		return nil, fmt.Errorf("clear stale host temporary storage: %w", err)
	}

	temporary := &hostTemporary{manifest: manifest}

	if config.Machine.Tmp.Backing != "host" {
		return temporary, nil
	}

	parent := config.Machine.Tmp.Directory
	if parent == "" {
		parent = config.Machine.Directory
	}

	err = os.MkdirAll(parent, 0700)
	if err != nil {
		return nil, err
	}

	temporary.directory = filepath.Join(parent, "contain-tmp-"+sessionlog.NewID())

	data, err := json.Marshal(temporary.directory)
	if err != nil {
		return nil, err
	}

	// Record the owned subdirectory before creating it, including when its parent
	// is outside the image. A later startup can clean it even after config changes.
	file, err := os.OpenFile(manifest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}

	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()

	err = errors.Join(writeErr, syncErr, closeErr)
	if err != nil {
		os.Remove(manifest)

		return nil, err
	}

	err = os.Mkdir(temporary.directory, 0700)
	if err != nil {
		return nil, errors.Join(err, os.Remove(manifest))
	}

	err = checkSessionDirectory(temporary.directory, true)
	if err != nil {
		return nil, errors.Join(err, temporary.close())
	}

	return temporary, nil
}

func clearHostTemporary(manifest string) error {
	data, err := os.ReadFile(manifest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	var directory string

	err = json.Unmarshal(data, &directory)
	if err != nil {
		return err
	}

	if !filepath.IsAbs(directory) || !strings.HasPrefix(filepath.Base(directory), "contain-tmp-") {
		return errors.New("invalid host temporary storage manifest")
	}

	err = removeTemporaryDirectory(directory)
	if err != nil {
		return err
	}

	return os.Remove(manifest)
}

func temporaryMount(directory string) mount.Mount {
	return mount.Mount{Tag: "contain_tmp", HostPath: directory, GuestPath: "/tmp"}
}

func guestTemporaryPolicy() sessionwire.Temporary {
	temporary := sessionwire.Temporary{Backing: config.Machine.Tmp.Backing}
	if temporary.Backing == "memory" {
		// Configuration validation has already checked the size.
		temporary.Size, _ = config.Machine.Tmp.Bytes()
	}

	return temporary
}

func removeTemporaryDirectory(directory string) error {
	err := os.RemoveAll(directory)
	if !errors.Is(err, os.ErrPermission) {
		return err
	}

	// Guests may create read-only files or unsearchable directories. Restore
	// owner access only after teardown, without following guest-created symlinks.
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}

		mode := os.FileMode(0600)

		if entry.IsDir() {
			mode = 0700
		}

		return os.Chmod(path, mode)
	})

	if err != nil {
		return err
	}

	return os.RemoveAll(directory)
}
