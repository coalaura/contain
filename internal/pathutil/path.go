package pathutil

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

const (
	GuestHome            = "/root"
	GuestTemporary       = "/tmp/.contain-tmp"
	LegacyGuestTemporary = "/var/lib/contain-tmp"
)

// Filesystem socket addresses need a trailing NUL in sockaddr_un.
const socketPathLimit = len(syscall.RawSockaddrUnix{}.Path) - 1

func ValidateSocketPaths(paths ...string) error {
	var longest string

	for _, address := range paths {
		if len(address) > len(longest) {
			longest = address
		}
	}

	if len(longest) <= socketPathLimit {
		return nil
	}

	variable := "TMPDIR"

	if runtime.GOOS == "windows" {
		variable = "TMP and TEMP"
	}

	return fmt.Errorf("host Unix socket path is too long: %q (%d bytes, maximum %d); set %s to a shorter directory", longest, len(longest), socketPathLimit, variable)
}

func Host(value string) (string, error) {
	if value == "" {
		return "", errors.New("host path cannot be empty")
	}

	if value[0] == '~' {
		if len(value) > 1 && !os.IsPathSeparator(value[1]) {
			return "", errors.New("home paths must use ~ alone or followed by a path separator")
		}

		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve host home: %w", err)
		}

		value = filepath.Join(home, value[1:])
	}

	return filepath.Abs(value)
}

func Guest(value string) (string, error) {
	absolute := path.IsAbs(value) || strings.HasPrefix(value, "~/")

	control := strings.ContainsFunc(value, func(character rune) bool {
		return character < ' ' || character == '\x7f'
	})

	if !absolute || path.Clean(value) != value || value == "/" || control {
		return "", errors.New("must be a clean absolute guest path or ~/... without control characters")
	}

	if strings.HasPrefix(value, "~/") {
		return GuestHome + value[1:], nil
	}

	return value, nil
}

func GuestWithin(value, parent string) bool {
	suffix, found := strings.CutPrefix(value, parent)
	return found && (suffix == "" || suffix[0] == '/')
}
