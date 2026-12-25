package image

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

// SystemUUID is called with the image locked, including for temporary boots.
// Keep the identity independent of the host and the guest filesystem.
func SystemUUID(disk string) (string, error) {
	directory := filepath.Dir(disk)
	path := filepath.Join(directory, "system.uuid")

	data, err := os.ReadFile(path)
	if err == nil {
		id, err := uuid.ParseBytes(data)
		if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 {
			return "", fmt.Errorf("invalid system UUID in %q", path)
		}

		return id.String(), nil
	}

	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	// Publish only a complete UUID so an interrupted first boot can retry.
	temporary, err := os.CreateTemp(directory, ".system.uuid-*")
	if err != nil {
		return "", err
	}

	defer os.Remove(temporary.Name())

	identity := uuid.NewString()

	_, err = temporary.WriteString(identity)
	closeErr := temporary.Close()

	if err != nil || closeErr != nil {
		return "", errors.Join(err, closeErr)
	}

	err = os.Rename(temporary.Name(), path)
	if err != nil {
		return "", err
	}

	return identity, nil
}
