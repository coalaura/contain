package sessionlog

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// Read treats the two retained files as one byte stream: rotation can split
// a line or even a UTF-8 character. A negative tail selects all output.
func Read(ctx context.Context, output io.Writer, name string, tail int, follow bool) error {
	previous := strings.TrimSuffix(name, ".log") + ".1.log"
	buffer := make([]byte, 32*1024)

	var last os.FileInfo

	for {
		info, err := readLogs(output, name, previous, last, tail, buffer)
		if err != nil || !follow {
			return err
		}

		last = info

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func readLogs(output io.Writer, name, previous string, last os.FileInfo, tail int, buffer []byte) (os.FileInfo, error) {
	current, info, err := openLog(name)
	if err != nil {
		return nil, err
	}

	defer current.Close()

	var (
		before int64
		size   int64
		offset int64
	)

	if info != nil {
		size = info.Size()

		if os.SameFile(info, last) {
			if size >= last.Size() {
				offset = last.Size()
			}

			return info, copyLog(output, current, offset, size, buffer)
		}
	}

	// Open the active file first. If it rotated before opening the
	// previous file, both handles may refer to the same generation.
	old, prior, err := openLog(previous)
	if err != nil {
		return nil, err
	}

	defer old.Close()

	if prior != nil && !os.SameFile(prior, info) {
		before = prior.Size()

		if os.SameFile(prior, last) {
			offset = last.Size()
		}

		if info == nil {
			info = prior
		}
	}

	if info == nil {
		return nil, os.ErrNotExist
	}

	if last == nil && tail >= 0 {
		offset, err = tailOffset(old, current, before, size, tail, buffer)
		if err != nil {
			return nil, err
		}
	}

	if offset < before {
		err = copyLog(output, old, offset, before, buffer)
		if err != nil {
			return nil, err
		}
	}

	return info, copyLog(output, current, max(0, offset-before), size, buffer)
}

func tailOffset(old, current *os.File, before, size int64, lines int, buffer []byte) (int64, error) {
	end := before + size

	if lines == 0 {
		return end, nil
	}

	for position := end; position > 0; {
		file := current
		base := before

		if position <= before {
			file = old
			base = 0
		}

		start := max(base, position-int64(len(buffer)))
		chunk := buffer[:position-start]

		_, err := file.ReadAt(chunk, start-base)
		if err != nil {
			return 0, err
		}

		for index, value := range slices.Backward(chunk) {
			after := start + int64(index) + 1
			if value == '\n' && after != end {
				lines--
				if lines == 0 {
					return after, nil
				}
			}
		}

		position = start
	}

	return 0, nil
}

func copyLog(output io.Writer, file *os.File, offset, size int64, buffer []byte) error {
	if size <= offset {
		return nil
	}

	_, err := io.CopyBuffer(output, io.NewSectionReader(file, offset, size-offset), buffer)
	return err
}

func openLog(name string) (*os.File, os.FileInfo, error) {
	file, err := openReader(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}

	if err != nil {
		return nil, nil, err
	}

	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("expected a regular log file")
	}

	if err != nil {
		file.Close()

		return nil, nil, err
	}

	return file, info, nil
}
