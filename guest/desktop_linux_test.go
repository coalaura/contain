package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

type desktopArchiveTest struct {
	name  string
	kind  byte
	valid bool
}

func TestExtractDesktop(t *testing.T) {
	tests := []desktopArchiveTest{
		{"b/xterm", tar.TypeReg, true},
		{"../escape", tar.TypeReg, false},
		{"/absolute", tar.TypeReg, false},
		{"link", tar.TypeSymlink, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var input bytes.Buffer

			gz := gzip.NewWriter(&input)
			tw := tar.NewWriter(gz)

			err := tw.WriteHeader(&tar.Header{Name: test.name, Typeflag: test.kind, Mode: 04755})
			if err != nil {
				t.Fatal(err)
			}

			err = tw.Close()
			if err != nil {
				t.Fatal(err)
			}

			err = gz.Close()
			if err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()

			err = extractDesktop(&input, dir)
			if (err == nil) != test.valid {
				t.Fatalf("extract: %v", err)
			}

			if test.valid {
				info, err := os.Stat(filepath.Join(dir, test.name))
				if err != nil || info.Mode()&os.ModeSetuid != 0 || info.Mode()&0100 == 0 {
					t.Fatal("invalid mode", err)
				}
			}
		})
	}
}
