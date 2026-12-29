package opencode

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/coalaura/contain/internal/pathutil"
	"golang.org/x/sys/unix"
)

func (entry *Entry) owned() bool {
	if entry.Label != label || len(entry.ID) != len(idPrefix)+2*idBytes || !strings.HasPrefix(entry.ID, idPrefix) {
		return false
	}

	return entry.Value == placeholderValue(entry.Value.MethodID)
}

// Provision runs in the guest, before the session broker accepts clients.
func Provision(input io.Reader) error {
	binary, err := exec.LookPath("opencode")
	if errors.Is(err, exec.ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	desired, err := io.ReadAll(input)
	if err != nil {
		return err
	}

	directory, database, err := guestPaths()
	if err != nil {
		return err
	}

	err = os.MkdirAll(directory, 0700)
	if err != nil {
		return err
	}

	// A directory lock survives marker replacement and needs no stale lock recovery.
	lock, err := os.Open(directory)
	if err != nil {
		return err
	}

	defer lock.Close()

	err = unix.Flock(int(lock.Fd()), unix.LOCK_EX)
	if err != nil {
		return err
	}

	marker := filepath.Join(directory, ".host-managed-auth")

	previous, err := os.ReadFile(marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	stamp := databaseStamp(database, desired)
	if stamp != "" && string(previous) == stamp {
		return nil
	}

	if stamp == "" && bytes.Equal(desired, []byte("[]")) {
		return nil
	}

	info, err := os.Stat(binary)
	if err != nil {
		return err
	}

	legacy := fmt.Sprintf("v1:%s:%d:%d", binary, info.Size(), info.ModTime().UnixNano())
	if string(previous) == legacy {
		return nil
	}

	// A failed change must not leave the old plan marked complete, even if
	// the host switches back to that plan before the next boot.
	if len(previous) != 0 {
		err = os.Remove(marker)
		if err != nil {
			return err
		}
	}

	err = reconcile(binary, desired, stamp != "")
	if err == nil {
		stamp = databaseStamp(database, desired)
	}

	if err != nil || stamp == "" {
		// V1 has no auth import. Probe only on failure, never on a normal V2 boot.
		version, versionErr := exec.Command(binary, "--version").Output()
		if versionErr != nil || !strings.HasPrefix(strings.TrimPrefix(string(version), "opencode v"), "1.") {
			return errors.Join(errors.New("could not initialize guest OpenCode credentials"), err)
		}

		stamp = legacy
	}

	return pathutil.WriteAtomic(marker, ".host-managed-auth-*", func(file *os.File) error {
		_, err := file.WriteString(stamp)

		return err
	})
}

func guestPaths() (string, string, error) {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}

		data = filepath.Join(home, ".local", "share")
	}

	directory := filepath.Join(data, "opencode")

	database := os.Getenv("OPENCODE_DB")
	if database == "" {
		database = "opencode.db"
	}

	if !filepath.IsAbs(database) {
		database = filepath.Join(directory, database)
	}

	return directory, database, nil
}

func databaseStamp(database string, desired []byte) string {
	// Sessions constantly change the database's size and mtime. Check its
	// identity instead so replacing the database invalidates the marker.
	var stat unix.Statx_t

	err := unix.Statx(unix.AT_FDCWD, database, 0, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &stat)
	if err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Size == 0 {
		return ""
	}

	return fmt.Sprintf("%x:%d:%d:%d", sha256.Sum256(desired), stat.Ino, stat.Btime.Sec, stat.Btime.Nsec)
}

func reconcile(binary string, desired []byte, existing bool) error {
	if !existing {
		return importCredentials(binary, desired)
	}

	// Export can contain unrelated guest secrets. Keep it in memory in the
	// guest and never forward command output or decoding errors to the console.
	output, err := authCommand(binary, "export").Output()
	if err != nil {
		return errors.New("guest opencode auth export failed")
	}

	var (
		current []Entry
		wanted  []Entry
	)

	if json.Unmarshal(output, &current) != nil || json.Unmarshal(desired, &wanted) != nil {
		return errors.New("invalid OpenCode credential list")
	}

	present := make(map[string]*Entry, len(current))

	for index := range current {
		entry := &current[index]
		present[entry.ID] = entry
	}

	missing := wanted[:0]

	for index := range wanted {
		entry := &wanted[index]

		found, exists := present[entry.ID]
		if !exists {
			missing = append(missing, *entry)

			continue
		}

		// Import skips duplicate IDs and keeps the guest's active selection.
		if found.IntegrationID != entry.IntegrationID || found.Label != entry.Label || found.Value != entry.Value {
			return errors.New("guest OpenCode placeholder ID already in use")
		}

		delete(present, entry.ID)
	}

	// Import replacements before logout. OpenCode selects the newest remaining
	// account when removing an active one, and leaves other selections alone.
	if len(missing) > 0 {
		payload, err := json.Marshal(missing)
		if err != nil {
			return err
		}

		err = importCredentials(binary, payload)
		if err != nil {
			return err
		}
	}

	for _, entry := range present {
		if !entry.owned() {
			continue
		}

		// Logout resolves the integration even for an exact credential ID.
		// A removed custom provider may no longer be configured in the guest.
		config, err := json.Marshal(map[string]any{
			"provider": map[string]any{
				entry.IntegrationID: map[string]any{
					"options": struct{}{},
				},
			},
		})

		if err != nil {
			return err
		}

		command := authCommand(binary, "logout", "--", entry.IntegrationID, entry.ID)
		command.Env = append(command.Environ(), "OPENCODE_CONFIG_CONTENT="+string(config))

		err = command.Run()
		if err != nil {
			return errors.New("guest opencode auth logout failed")
		}
	}

	return nil
}

func importCredentials(binary string, payload []byte) error {
	command := authCommand(binary, "import")
	command.Stdin = bytes.NewReader(payload)

	err := command.Run()
	if err != nil {
		return errors.New("guest opencode auth import failed")
	}

	return nil
}

func authCommand(binary, action string, arguments ...string) *exec.Cmd {
	command := exec.Command(binary, "auth", action, "--standalone")
	command.Args = append(command.Args, arguments...)
	command.Dir = "/"

	return command
}
