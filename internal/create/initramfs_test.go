package create

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/coalaura/contain/internal/image"
)

func TestGuestBootSupport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "initramfs")
	script := strings.ReplaceAll(bootScript, "\r\n", "\n")

	_, script, found := strings.Cut(script, "<<'INIT'\n")
	if !found {
		t.Fatal("missing init script")
	}

	script, _, found = strings.Cut(script, "\nINIT\n")
	if !found {
		t.Fatal("unterminated init script")
	}

	writeBootArchive(t, path, script)

	features, err := image.InspectBoot(path)
	if err != nil || !features.UART {
		t.Fatalf("inspect guest init: %+v, %v", features, err)
	}

	writeBootArchive(t, path, "#!/bin/sh\n# contain-getty: ttyS0\n")

	_, err = image.InspectBoot(path)
	if err == nil || !strings.Contains(err.Error(), "lacks initdc support") {
		t.Fatalf("expected legacy initramfs rejection, got %v", err)
	}
}

func TestInstallerFiles(t *testing.T) {
	install := Installation{Kernel: DefaultKernel, Tools: true}

	files, err := installerFiles("https://example.org", "__INSTALL_TEST:", install, []byte("certificate"))
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range files {
		if strings.Contains(strings.ToLower(file.name), "contain") || strings.Contains(strings.ToLower(file.body), "contain") {
			t.Errorf("installer entry %q references the host project", file.name)
		}
	}
}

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
	offset = checkEntry(t, archive, offset, "sbin/initdc", 0o100700, agent)

	checkEntry(t, archive, offset, "TRAILER!!!", 0, nil)
}

func writeBootArchive(t *testing.T, path, script string) {
	t.Helper()

	var archive bytes.Buffer

	compressed := gzip.NewWriter(&archive)

	_, err := compressed.Write([]byte(script))
	if err != nil {
		t.Fatal(err)
	}

	err = compressed.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, archive.Bytes(), 0o600)
	if err != nil {
		t.Fatal(err)
	}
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
