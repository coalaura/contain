//go:build ignore

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const projectModule = "github.com/coalaura/contain"

type guestPackage struct {
	Dir        string
	ImportPath string
	GoFiles    []string
}

func main() {
	err := generate()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}

func generate() error {
	output, err := filepath.Abs("guest/guest-agent")
	if err != nil {
		return err
	}

	root, err := os.MkdirTemp("", "initdc-*")
	if err != nil {
		return err
	}

	defer os.RemoveAll(root)

	// Even stripped binaries retain module paths in build info, type names and stack traces.
	err = stageModule(root)
	if err != nil {
		return err
	}

	err = stageGuest(root)
	if err != nil {
		return err
	}

	build := guestGo("build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid= -B none", "-o", output, ".")
	build.Dir = root
	build.Stdout = os.Stdout

	return build.Run()
}

func stageModule(root string) error {
	module, err := os.ReadFile("go.mod")
	if err != nil {
		return err
	}

	module = bytes.Replace(module, []byte("module "+projectModule), []byte("module initdc"), 1)

	err = os.WriteFile(filepath.Join(root, "go.mod"), module, 0600)
	if err != nil {
		return err
	}

	checksums, err := os.ReadFile("go.sum")
	if err != nil {
		return err
	}

	return os.WriteFile(filepath.Join(root, "go.sum"), checksums, 0600)
}

func stageGuest(root string) error {
	list := guestGo("list", "-deps", "-json=Dir,ImportPath,GoFiles", "./guest")

	data, err := list.Output()
	if err != nil {
		return err
	}

	// go list -deps emits dependencies before their importers.
	decoder := json.NewDecoder(bytes.NewReader(data))
	imports := make(map[string]string, 8)

	for {
		var pkg guestPackage

		err = decoder.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if !strings.HasPrefix(pkg.ImportPath, projectModule+"/") {
			continue
		}

		directory := root

		if pkg.ImportPath != projectModule+"/guest" {
			name := fmt.Sprintf("p%d", len(imports))
			imports[pkg.ImportPath] = "initdc/" + name
			directory = filepath.Join(root, name)
		}

		err = stagePackage(directory, &pkg, imports)
		if err != nil {
			return err
		}
	}
}

func stagePackage(directory string, pkg *guestPackage, imports map[string]string) error {
	err := os.MkdirAll(directory, 0700)
	if err != nil {
		return err
	}

	// go list selected the target's files. Keep their lexical order for package initialization.
	for index, name := range pkg.GoFiles {
		source, err := rewriteImports(filepath.Join(pkg.Dir, name), imports)
		if err != nil {
			return err
		}

		target := filepath.Join(directory, fmt.Sprintf("f%04d.go", index))

		err = os.WriteFile(target, source, 0600)
		if err != nil {
			return err
		}
	}

	return nil
}

func rewriteImports(path string, imports map[string]string) ([]byte, error) {
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	positions := token.NewFileSet()

	file, err := parser.ParseFile(positions, path, source, parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}

	// Reuse the source buffer: every replacement is shorter than its original import.
	output := source[:0]
	start := 0

	for _, spec := range file.Imports {
		original, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, err
		}

		replacement, ok := imports[original]
		if !ok {
			continue
		}

		offset := positions.PositionFor(spec.Path.Pos(), false).Offset
		output = append(output, source[start:offset]...)
		output = strconv.AppendQuote(output, replacement)
		start = positions.PositionFor(spec.Path.End(), false).Offset
	}

	return append(output, source[start:]...), nil
}

func guestGo(args ...string) *exec.Cmd {
	command := exec.Command("go", args...)
	command.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "GOAMD64=v1", "CGO_ENABLED=0", "GOWORK=off")
	command.Stderr = os.Stderr

	return command
}
