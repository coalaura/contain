package sessionlog

import (
	"bytes"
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

type logReader struct {
	output  io.Writer
	match   func([]byte) bool
	buffer  []byte
	pending int
}

var errLongLine = errors.New("filtered log line exceeds 32 KiB")

// Read treats the two retained files as one byte stream: rotation can split
// a line or even a UTF-8 character. A negative tail selects all output.
func Read(ctx context.Context, output io.Writer, name string, tail int, follow bool, match func([]byte) bool) error {
	previous := strings.TrimSuffix(name, ".log") + ".1.log"
	reader := logReader{output: output, match: match, buffer: make([]byte, 32*1024)}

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
			err = readLogs(&reader, current, old, last, tail)

			old.file.Close()
			last.file.Close()

			last = current
		}

		if err != nil {
			return err
		}

		if !follow {
			line := reader.buffer[:reader.pending]
			if len(line) > 0 && match(line) {
				_, err = output.Write(line)
			}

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

func readLogs(reader *logReader, current, old, last logFile, tail int) error {
	var (
		before int64
		offset int64
	)

	size := current.info.Size()

	if os.SameFile(current.info, last.info) {
		if size >= last.info.Size() {
			offset = last.info.Size()
		}

		return copyLog(reader, current.file, offset, size)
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

		err = copyLog(reader, last.file, last.info.Size(), final.Size())
		if err != nil {
			return err
		}
	} else if tail >= 0 {
		var err error

		offset, err = tailOffset(reader, old.file, current.file, before, size, tail)
		if err != nil {
			return err
		}
	}

	if offset < before {
		err := copyLog(reader, old.file, offset, before)
		if err != nil {
			return err
		}
	}

	return copyLog(reader, current.file, max(0, offset-before), size)
}

func tailOffset(reader *logReader, old, current *os.File, before, size int64, lines int) (int64, error) {
	end := before + size

	if lines == 0 {
		return end, nil
	}

	buffer := reader.buffer
	pending := 0

	for position := end; position > 0; {
		file := current
		base := before

		if position <= before {
			file = old
			base = 0
		}

		if pending == len(buffer) {
			return 0, errLongLine
		}

		start := max(base, position-int64(len(buffer)-pending))
		data := buffer[len(buffer)-pending-int(position-start):]
		chunk := data[:position-start]

		_, err := file.ReadAt(chunk, start-base)
		if err != nil {
			return 0, err
		}

		limit := len(data)

		for index, value := range slices.Backward(chunk) {
			if value != '\n' {
				continue
			}

			after := start + int64(index) + 1
			if after != end && (reader.match == nil || reader.match(data[index+1:limit])) {
				lines--
				if lines == 0 {
					return after, nil
				}
			}

			limit = index
		}

		// Keep the first partial line for the next chunk, even across rotation.
		if reader.match != nil {
			pending = limit
			copy(buffer[len(buffer)-pending:], data[:limit])
		}

		position = start
	}

	return 0, nil
}

func copyLog(reader *logReader, file *os.File, offset, size int64) error {
	if size <= offset {
		return nil
	}

	if reader.match == nil {
		_, err := io.CopyBuffer(reader.output, io.NewSectionReader(file, offset, size-offset), reader.buffer)
		return err
	}

	for offset < size {
		space := reader.buffer[reader.pending:]
		if len(space) == 0 {
			return errLongLine
		}

		count, err := file.ReadAt(space[:min(int64(len(space)), size-offset)], offset)
		if err != nil {
			return err
		}

		offset += int64(count)
		data := reader.buffer[:reader.pending+count]
		matched := reader.buffer[:0]

		for {
			index := bytes.IndexByte(data, '\n')
			if index < 0 {
				break
			}

			if reader.match(data[:index]) {
				// Compact in place; matched output never overtakes unread lines.
				matched = append(matched, data[:index+1]...)
			}

			data = data[index+1:]
		}

		if len(matched) > 0 {
			_, err = reader.output.Write(matched)
			if err != nil {
				return err
			}
		}

		reader.pending = copy(reader.buffer, data)
	}

	return nil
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
