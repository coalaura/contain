package image

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/ext4"
)

const (
	uartMarker  = "# getty: ttyS0\n"
	agentMarker = "# initdc: /sbin/initdc\n"
)

type BootFeatures struct {
	NVMe bool
	UART bool
}

// Older images use an hvc0 getty and may only include virtio_blk.
func InspectBoot(initrd string) (BootFeatures, error) {
	file, err := os.Open(initrd)
	if err != nil {
		return BootFeatures{}, err
	}

	defer file.Close()

	archive, err := gzip.NewReader(file)
	if err != nil {
		return BootFeatures{}, err
	}

	defer archive.Close()

	// Read one byte past the limit to distinguish it from a clean gzip EOF.
	limited := &io.LimitedReader{R: archive, N: 64<<20 + 1}
	buffer := make([]byte, 32<<10)

	var (
		overlap  int
		features BootFeatures
		agent    bool
	)

	for {
		count, err := limited.Read(buffer[overlap:])

		if limited.N == 0 {
			return BootFeatures{}, errors.New("uncompressed initramfs exceeds 64 MiB inspection limit")
		}

		if !features.NVMe || !features.UART || !agent {
			chunk := buffer[:overlap+count]

			// A NUL-terminated filename excludes references in modules.order.
			if !features.NVMe {
				features.NVMe = bytes.Contains(chunk, []byte("/nvme.ko.gz\x00")) || bytes.Contains(chunk, []byte("/nvme.ko\x00")) || bytes.Contains(chunk, []byte("/nvme.ko.zst\x00"))
			}

			features.UART = features.UART || bytes.Contains(chunk, []byte(uartMarker))
			agent = agent || bytes.Contains(chunk, []byte(agentMarker))

			// A filename can straddle two reads. Once found, only gzip's
			// checksum and the uncompressed size still need verification.
			overlap = min(len(chunk), max(len(uartMarker), len(agentMarker))-1)
			copy(buffer, chunk[len(chunk)-overlap:])
		}

		if errors.Is(err, io.EOF) {
			if !agent {
				return BootFeatures{}, errors.New("image initramfs lacks initdc support; recreate the image with contain create")
			}

			return features, nil
		}

		if err != nil {
			return BootFeatures{}, err
		}
	}
}

func AlpineVersion(path string) string {
	disk, err := os.Open(path)
	if err != nil {
		return "unknown"
	}

	defer disk.Close()

	info, err := disk.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "unknown"
	}

	filesystem, err := ext4.Read(file.New(disk, true), info.Size(), 0, 512)
	if err != nil {
		return "unknown"
	}

	defer filesystem.Close()

	release, err := filesystem.OpenFile("/etc/alpine-release", os.O_RDONLY)
	if err != nil {
		return "unknown"
	}

	defer release.Close()

	var buffer [128]byte

	count, err := io.ReadFull(release, buffer[:])
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "unknown"
	}

	version := strings.TrimSpace(string(buffer[:count]))
	if version == "" || version[0] < '0' || version[0] > '9' {
		return "unknown"
	}

	for index := range len(version) {
		character := version[index]

		letter := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		digit := character >= '0' && character <= '9'
		separator := character == '.' || character == '-' || character == '_'

		if !letter && !digit && !separator {
			return "unknown"
		}
	}

	return version
}

func Status(directory string) string {
	names := [...]string{"disk.raw", "vmlinuz-virt", "initramfs-virt"}

	for _, name := range names {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return "incomplete"
		}
	}

	return "ready"
}
