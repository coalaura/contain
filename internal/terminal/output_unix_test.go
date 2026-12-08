//go:build !windows

package terminal

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileWithoutDeadlines(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}

	defer file.Close()

	data := []byte{0, '\n', '\r', 0xff}
	count, err := WriteFile(context.Background(), file, data)

	if err != nil || count != len(data) {
		t.Fatalf("write: %d bytes, %v", count, err)
	}

	actual, err := os.ReadFile(file.Name())
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("output: %x, %v", actual, err)
	}
}
