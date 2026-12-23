package network

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func ValidateShares(dataDirectory, imageDirectory string, directories, snapshots []string) error {
	auth, err := networkAuthPath()
	if err != nil {
		return err
	}

	protected := []string{
		filepath.Join(dataDirectory, "images"),
		imageDirectory,
		filepath.Join(imageDirectory, "network", "ca", "authority.pem"),
		filepath.Join(dataDirectory, "network", "auth"),
		filepath.Join(dataDirectory, "network", "auth", "tokens.json"),
		auth,
	}

	defaultDatabase := filepath.Join(filepath.Dir(auth), "opencode.db")
	protected = appendDatabasePaths(protected, defaultDatabase)

	database := openCodeDatabasePath(auth)
	if database != defaultDatabase && database != ":memory:" {
		protected = appendDatabasePaths(protected, database)
	}

	for _, filename := range protected {
		private, pathErr := canonicalNetworkPath(filename)
		if pathErr != nil {
			return pathErr
		}

		for _, directory := range directories {
			mounted, mountErr := canonicalNetworkPath(directory)
			if mountErr != nil {
				return mountErr
			}

			if networkPathsContain(mounted, private) || networkPathsContain(private, mounted) {
				return fmt.Errorf("mount %q exposes host-only image data, network credentials or CA material", directory)
			}
		}

		for _, snapshot := range snapshots {
			source, sourceErr := canonicalNetworkPath(snapshot)
			if sourceErr != nil {
				return sourceErr
			}

			if networkPathsContain(private, source) || networkPathsContain(source, private) || sameNetworkFile(filename, snapshot) {
				return fmt.Errorf("snapshot %q exposes host-only image data, network credentials or CA material", snapshot)
			}
		}
	}

	return nil
}

func appendDatabasePaths(paths []string, database string) []string {
	// SQLite places journals next to the resolved database, including for a file symlink.
	resolved, err := canonicalNetworkPath(database)
	if err == nil {
		database = resolved
	}

	return append(paths, database, database+"-wal", database+"-shm", database+"-journal")
}

func canonicalNetworkPath(filename string) (string, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return "", err
	}

	resolved, err := filepath.EvalSymlinks(absolute)
	if os.IsNotExist(err) {
		parent := filepath.Dir(absolute)
		if parent == absolute {
			return "", err
		}

		resolved, err = canonicalNetworkPath(parent)
		resolved = filepath.Join(resolved, filepath.Base(absolute))
	}

	if runtime.GOOS == "windows" {
		resolved = strings.ToLower(resolved)
	}

	return resolved, err
}

func networkPathsContain(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func sameNetworkFile(first, second string) bool {
	firstInfo, firstErr := os.Stat(first)
	secondInfo, secondErr := os.Stat(second)

	return firstErr == nil && secondErr == nil && os.SameFile(firstInfo, secondInfo)
}
