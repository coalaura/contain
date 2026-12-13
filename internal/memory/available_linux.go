//go:build linux

package memory

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// Available returns the system's estimate of available physical RAM in bytes.
func Available() (uint64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}

	_, rest, found := strings.Cut(string(data), "MemAvailable:")
	line, _, _ := strings.Cut(rest, "\n")
	fields := strings.Fields(line)

	if !found || len(fields) != 2 || fields[1] != "kB" {
		return 0, errors.New("ram: missing or invalid MemAvailable in /proc/meminfo")
	}

	// Linux reports KiB. Reserve 10 bits for the conversion to bytes.
	kib, err := strconv.ParseUint(fields[0], 10, 64-10)
	if err != nil {
		return 0, err
	}

	return kib * 1024, nil
}
