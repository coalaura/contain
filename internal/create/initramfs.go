package create

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Alpine moves mounted filesystems into the new root before switch_root.
// Mount /run with OpenRC's defaults so it reuses the same tmpfs at startup.
const guestStart = `#!/bin/busybox sh
set -eu
/bin/busybox mkdir -p /run
/bin/busybox mount -t tmpfs -o mode=0755,nosuid,nodev,nr_inodes=800k,size=20%,strictatime tmpfs /run
/bin/busybox cp /contain-agent /run/initdc
exec /init "$@"
`

type initramfsEntry struct {
	name string
	mode uint32
	body string
}

//go:embed installer.sh
var installerScript string

//go:embed boot.sh
var bootScript string

//go:embed tools.sh
var toolsScript string

func GuestInitramfs(directory, path string, agent []byte) (string, error) {
	input, err := os.Open(path)
	if err != nil {
		return "", err
	}

	defer input.Close()

	output, err := os.CreateTemp(directory, "initramfs-*")
	if err != nil {
		return "", err
	}

	err = writeGuestInitramfs(output, input, agent)
	closeErr := output.Close()

	if err == nil {
		err = closeErr
	}

	if err != nil {
		os.Remove(output.Name())

		return "", err
	}

	return output.Name(), nil
}

func writeGuestInitramfs(output, input *os.File, agent []byte) error {
	size, err := io.Copy(output, input)
	if err != nil {
		return err
	}

	// Linux accepts an aligned, uncompressed newc archive after the gzip stream.
	var padding [4]byte

	_, err = output.Write(padding[:(-size)&3])
	if err != nil {
		return err
	}

	err = writeInitramfsEntry(output, "contain-start", 0100700, guestStart)
	if err != nil {
		return err
	}

	err = writeInitramfsFile(output, "contain-agent", 0100700, int64(len(agent)), bytes.NewReader(agent))
	if err != nil {
		return err
	}

	return writeInitramfsEntry(output, "TRAILER!!!", 0, "")
}

func AppendInstaller(path, repository, marker string, install Installation, publicCA []byte) error {
	files, err := installerFiles(repository, marker, install, publicCA)
	if err != nil {
		return err
	}

	return appendInitramfs(path, files)
}

func appendInitramfs(path string, files []initramfsEntry) error {
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}

	defer output.Close()

	// Linux unpacks concatenated initramfs archives, exposing our rdinit directly
	// alongside Alpine's existing tools, keys and early drivers.
	compressed := gzip.NewWriter(output)

	for _, entry := range files {
		err = writeInitramfsEntry(compressed, entry.name, entry.mode, entry.body)
		if err != nil {
			return err
		}
	}

	err = writeInitramfsEntry(compressed, "TRAILER!!!", 0, "")
	if err != nil {
		return err
	}

	err = compressed.Close()
	if err != nil {
		return err
	}

	return output.Close()
}

func installerFiles(repository, marker string, install Installation, publicCA []byte) ([]initramfsEntry, error) {
	// Only allow listed kernel and agent names into the shell scripts.
	err := install.Validate()
	if err != nil {
		return nil, err
	}

	packageName := "linux-" + install.Kernel
	repositories := repository + "/main\n" + repository + "/community\n"

	if install.Kernel == "stable" {
		// Tag edge so the base system and tools still use the stable release.
		packageName += "@edge"
		repositories += "@edge " + AlpineMirror + "/edge/community\n"
	}

	// Windows checkouts can use CRLF, but Linux requires LF in the shebang.
	script := strings.ReplaceAll(installerScript, "\r\n", "\n")
	script = strings.ReplaceAll(script, "@STATUS_MARKER@", marker)
	script = strings.ReplaceAll(script, "@KERNEL@", install.Kernel)
	script = strings.ReplaceAll(script, "@KERNEL_PACKAGE@", packageName)

	files := make([]initramfsEntry, 0, 5)
	files = append(files, initramfsEntry{name: "contain.crt", mode: 0100644, body: string(publicCA)})
	files = append(files, initramfsEntry{name: "contain-install.sh", mode: 0100755, body: script})
	files = append(files, initramfsEntry{name: "contain-boot.sh", mode: 0100755, body: strings.ReplaceAll(bootScript, "\r\n", "\n")})
	files = append(files, initramfsEntry{name: "etc/apk/repositories", mode: 0100644, body: repositories})

	if install.Tools || len(install.Agents) > 0 {
		body := strings.ReplaceAll(toolsScript, "\r\n", "\n")
		body = strings.ReplaceAll(body, "@TOOLS@", strconv.FormatBool(install.Tools))
		body = strings.ReplaceAll(body, "@AGENTS@", strings.Join(install.Agents, " "))

		files = append(files, initramfsEntry{name: "contain-tools.sh", mode: 0100755, body: body})
	}

	return files, nil
}

func writeInitramfsEntry(output io.Writer, name string, mode uint32, data string) error {
	return writeInitramfsFile(output, name, mode, int64(len(data)), strings.NewReader(data))
}

func writeInitramfsFile(output io.Writer, name string, mode uint32, size int64, data io.Reader) error {
	// A newc header is 110 bytes; both the NUL-terminated name and body end on
	// four-byte boundaries.
	_, err := fmt.Fprintf(output, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x", 1, mode, 0, 0, 1, 0, size, 0, 0, 0, 0, len(name)+1, 0)
	if err != nil {
		return err
	}

	_, err = io.WriteString(output, name)
	if err != nil {
		return err
	}

	var padding [4]byte

	_, err = output.Write(padding[:1+(-(110+len(name)+1)&3)])
	if err != nil {
		return err
	}

	written, err := io.Copy(output, data)
	if err != nil {
		return err
	}

	if written != size {
		return io.ErrUnexpectedEOF
	}

	_, err = output.Write(padding[:(-size)&3])
	return err
}
