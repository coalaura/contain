package snapshot

import (
	"archive/tar"
	"io"
	"os"
)

func archiveDirectory(source string, output io.Writer) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}

	defer root.Close()

	// An archive preserves symlinks without following them or creating host-side links.
	archive := tar.NewWriter(output)

	err = archive.AddFS(root.FS())
	if err != nil {
		return err
	}

	return archive.Close()
}
