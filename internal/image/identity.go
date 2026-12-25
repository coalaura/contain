package image

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/coalaura/contain/internal/pathutil"

	"github.com/google/uuid"
)

// SystemUUID is called with the image locked, including for temporary boots.
// Keep the identity independent of the host and the guest filesystem.
func SystemUUID(disk string) (string, error) {
	path := filepath.Join(filepath.Dir(disk), "system.uuid")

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

	identity := uuid.NewString()

	err = pathutil.WriteAtomic(path, ".system.uuid-*", func(file *os.File) error {
		_, err := file.WriteString(identity)

		return err
	})

	if err != nil {
		return "", err
	}

	return identity, nil
}
