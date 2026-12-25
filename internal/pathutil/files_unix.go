//go:build !windows

package pathutil

import (
	"os"
	"path/filepath"
)

func replaceFile(source, destination string) error {
	err := os.Rename(source, destination)
	if err != nil {
		return err
	}

	directory, err := os.Open(filepath.Dir(destination))
	if err != nil {
		return err
	}

	defer directory.Close()

	return directory.Sync()
}
