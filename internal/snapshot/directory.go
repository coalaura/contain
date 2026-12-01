package snapshot

import (
	"archive/tar"
	"errors"
	"os"
)

func archiveDirectory(source, destination string) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}

	defer root.Close()

	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}

	// An archive preserves symlinks without following them or creating host-side links.
	archive := tar.NewWriter(output)
	err = archive.AddFS(root.FS())
	archiveErr := archive.Close()
	closeErr := output.Close()

	return errors.Join(err, archiveErr, closeErr)
}
