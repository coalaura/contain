package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReplaceDirectory(t *testing.T) {
	parent := t.TempDir()

	target := filepath.Join(parent, "installed")
	staged := filepath.Join(parent, "staged")

	names := []string{"previous", "new"}

	for _, name := range names {
		err := os.Mkdir(staged, 0700)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(filepath.Join(staged, name), nil, 0600)
		if err != nil {
			t.Fatal(err)
		}

		err = replaceDirectory(staged, target)
		if err != nil {
			t.Fatal(err)
		}

		_, err = os.Stat(filepath.Join(target, name))
		if err != nil {
			t.Fatal(err)
		}
	}

	_, err := os.Stat(filepath.Join(staged, "previous"))
	if err != nil {
		t.Fatalf("old tree unavailable for cleanup: %v", err)
	}

	err = replaceDirectory(filepath.Join(parent, "missing"), target)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing staging directory: %v", err)
	}

	_, err = os.Stat(filepath.Join(target, "new"))
	if err != nil {
		t.Fatalf("failed replacement lost installed tree: %v", err)
	}
}
