package main

import (
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"testing"
)

func TestGuestAgentMetadata(t *testing.T) {
	reader := bytes.NewReader(guestAgentBinary)

	info, err := buildinfo.Read(reader)
	if err != nil {
		t.Fatal(err)
	}

	if info.Path != "initdc" || info.Main.Path != "initdc" {
		t.Fatalf("unexpected guest build paths: %q, %q", info.Path, info.Main.Path)
	}

	binary, err := elf.NewFile(reader)
	if err != nil {
		t.Fatal(err)
	}

	sections := []string{".symtab", ".debug_info", ".note.go.buildid", ".note.gnu.build-id"}

	for _, name := range sections {
		if binary.Section(name) != nil {
			t.Errorf("guest contains %s", name)
		}
	}

	// Go keeps package and file paths outside the ELF symbol and debug sections.
	identifiers := []string{"coalaura", "internal/sessionwire", "sessions_linux.go", "contain-", "contain_", "user.contain.", "CONTAIN_", "CONTAIN2"}

	for _, identifier := range identifiers {
		if bytes.Contains(guestAgentBinary, []byte(identifier)) {
			t.Errorf("guest contains %q", identifier)
		}
	}
}
