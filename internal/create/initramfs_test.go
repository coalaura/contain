package create

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestGuestInitramfs(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "base")

	base := []byte("base!")
	agent := []byte("agent\x00!")

	err := os.WriteFile(path, base, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	extended, err := GuestInitramfs(directory, path, agent)
	if err != nil {
		t.Fatal(err)
	}

	original, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, base) {
		t.Fatalf("base archive changed: %q, %v", original, err)
	}

	archive, err := os.ReadFile(extended)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.HasPrefix(archive, base) {
		t.Fatal("missing base archive")
	}

	offset := (len(base) + 3) &^ 3
	offset = checkEntry(t, archive, offset, "contain-start", 0o100700, []byte(guestStart))
	offset = checkEntry(t, archive, offset, "contain-agent", 0o100700, agent)

	checkEntry(t, archive, offset, "TRAILER!!!", 0, nil)
}

func checkEntry(t *testing.T, archive []byte, offset int, name string, mode int, body []byte) int {
	t.Helper()

	if len(archive) < offset+110 {
		t.Fatalf("missing header for %s", name)
	}

	header := archive[offset : offset+110]

	field := func(start int) int {
		value, err := strconv.ParseUint(string(header[start:start+8]), 16, 32)
		if err != nil {
			t.Fatal(err)
		}

		return int(value)
	}

	if string(header[:6]) != "070701" || field(14) != mode || field(54) != len(body) || field(94) != len(name)+1 {
		t.Fatalf("invalid newc header for %s: %q", name, header)
	}

	offset += 110
	if !bytes.HasPrefix(archive[offset:], []byte(name+"\x00")) {
		t.Fatalf("missing name %s", name)
	}

	offset = (offset + len(name) + 4) &^ 3
	if offset > len(archive) || !bytes.HasPrefix(archive[offset:], body) {
		t.Fatalf("incorrect contents of %s", name)
	}

	return (offset + len(body) + 3) &^ 3
}
