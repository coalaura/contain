package pathutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func FilesExist(files ...string) error {
	for _, file := range files {
		stat, err := os.Stat(file)
		if os.IsNotExist(err) {
			return fmt.Errorf("%q does not exist", file)
		} else if err != nil {
			return err
		}

		if stat.IsDir() {
			return fmt.Errorf("%q is a directory", file)
		} else if stat.Size() == 0 {
			return fmt.Errorf("%q is empty", file)
		}
	}

	return nil
}

// WriteAtomic syncs and closes a temporary file before publishing it in the same directory.
func WriteAtomic(filename, pattern string, write func(*os.File) error) error {
	file, err := os.CreateTemp(filepath.Dir(filename), pattern)
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	err = write(file)
	if err == nil {
		err = file.Sync()
	}

	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}

	return replaceFile(file.Name(), filename)
}
