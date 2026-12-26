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

type logFile struct {
	file *os.File
	info os.FileInfo
}

// Read treats the two retained files as one byte stream: rotation can split
// a line or even a UTF-8 character. A negative tail selects all output.
func Read(ctx context.Context, output io.Writer, name string, tail int, follow bool) error {
	previous := strings.TrimSuffix(name, ".log") + ".1.log"
	buffer := make([]byte, 32*1024)

	var last logFile

	defer func() {
		last.file.Close()
	}()

	for {
		current, old, err := openLogs(ctx, name, previous, last.info)
		if err != nil {
			return err
		}

		if current.file == nil && last.file == nil {
			return os.ErrNotExist
		}

		// Pin the last generation until its successor is open. Otherwise a
		// second rotation can reuse its inode and look like an append.
		if current.file != nil {
			err = readLogs(output, current, old, last, tail, buffer)

			old.file.Close()
			last.file.Close()

			last = current
		}

		if err != nil || !follow {
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func openLogs(ctx context.Context, name, previous string, last os.FileInfo) (logFile, logFile, error) {
	current, err := openLog(name)

	for err == nil && !os.SameFile(current.info, last) {
		old, openErr := openLog(previous)
		if openErr != nil {
			current.file.Close()

			return logFile{}, logFile{}, openErr
		}

		if current.file == nil || os.SameFile(current.info, old.info) {
			current.file.Close()

			return old, logFile{}, nil
		}

		if old.file == nil || os.SameFile(old.info, last) || ctx.Err() != nil {
			return current, old, nil
		}

		// If both generations are new, rotation between opens could put a
		// newer file under the previous name. Confirm their order.
		observed := current
		current, err = openLog(name)
		observed.file.Close()

		if os.SameFile(current.info, observed.info) {
			return current, old, nil
		}

		old.file.Close()
	}

	return current, logFile{}, err
}

func readLogs(output io.Writer, current, old, last logFile, tail int, buffer []byte) error {
	var (
		before int64
		offset int64
	)

	size := current.info.Size()

	if os.SameFile(current.info, last.info) {
		if size >= last.info.Size() {
			offset = last.info.Size()
		}

		return copyLog(output, current.file, offset, size, buffer)
	}

	if old.file != nil {
		before = old.info.Size()
	}

	if os.SameFile(old.info, last.info) {
		offset = last.info.Size()
	} else if last.file != nil {
		// Several rotations can leave unread bytes only on the open handle.
		final, err := last.file.Stat()
		if err != nil {
			return err
		}

		err = copyLog(output, last.file, last.info.Size(), final.Size(), buffer)
		if err != nil {
			return err
		}
	} else if tail >= 0 {
		var err error

		offset, err = tailOffset(old.file, current.file, before, size, tail, buffer)
		if err != nil {
			return err
		}
	}

	if offset < before {
		err := copyLog(output, old.file, offset, before, buffer)
		if err != nil {
			return err
		}
	}

	return copyLog(output, current.file, max(0, offset-before), size, buffer)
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

func openLog(name string) (logFile, error) {
	file, err := openReader(name)
	if errors.Is(err, os.ErrNotExist) {
		return logFile{}, nil
	}

	if err != nil {
		return logFile{}, err
	}

	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("expected a regular log file")
	}

	if err != nil {
		file.Close()

		return logFile{}, err
	}

	return logFile{file: file, info: info}, nil
}
