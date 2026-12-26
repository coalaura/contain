package network

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/snapshot"
)

func ValidateShares(dataDirectory, imageDirectory string, mounts []mount.Mount, snapshots []snapshot.Snapshot) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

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
		filepath.Join(home, ".claude.json"),
	}

	agent, err := piAgentDirectory(os.Getenv("PI_CODING_AGENT_DIR"))
	if err != nil {
		return err
	}

	protected = appendClientStores(protected, filepath.Join(home, ".codex"), os.Getenv("CODEX_HOME"), "auth.json")
	protected = appendClientStores(protected, filepath.Join(home, ".claude"), os.Getenv("CLAUDE_CONFIG_DIR"), ".credentials.json", ".claude.json")
	protected = appendClientStores(protected, filepath.Join(home, ".pi", "agent"), agent, "auth.json", "models.json")
	protected = appendClientStores(protected, filepath.Join(home, ".config", "anthropic"), os.Getenv("ANTHROPIC_CONFIG_DIR"), "credentials")

	if runtime.GOOS == "windows" {
		roaming := os.Getenv("APPDATA")
		if roaming == "" {
			roaming = filepath.Join(home, "AppData", "Roaming")
		}

		protected = append(protected, filepath.Join(roaming, "Anthropic", "credentials"))
	}

	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg != "" {
		protected = append(protected, filepath.Join(xdg, "anthropic", "credentials"))
	}

	defaultDirectory := filepath.Join(home, ".local", "share", "opencode")
	if filepath.Dir(auth) != defaultDirectory {
		protected = append(protected, filepath.Join(defaultDirectory, "auth.json"))
		protected = appendDatabasePaths(protected, filepath.Join(defaultDirectory, "opencode.db"))
	}

	defaultDatabase := filepath.Join(filepath.Dir(auth), "opencode.db")
	protected = appendDatabasePaths(protected, defaultDatabase)

	database := openCodeDatabasePath(auth)
	if database != defaultDatabase && database != ":memory:" {
		protected = appendDatabasePaths(protected, database)
	}

	for index, filename := range protected {
		private, pathErr := canonicalNetworkPath(filename)
		if pathErr != nil {
			return pathErr
		}

		protected[index] = private
	}

	var trusted []string

	for index := range mounts {
		directory := mounts[index].HostPath

		mounted, mountErr := canonicalNetworkPath(directory)
		if mountErr != nil {
			return mountErr
		}

		for _, private := range protected {
			if networkPathsContain(mounted, private) || networkPathsContain(private, mounted) {
				return fmt.Errorf("mount %q exposes host-only image data, network credentials or CA material", directory)
			}
		}

		if mounts[index].Readonly {
			continue
		}

		if trusted == nil {
			trusted, err = trustedOpenCodePaths(home)
			if err != nil {
				return err
			}
		}

		for _, filename := range trusted {
			if networkPathsContain(mounted, filename) {
				return fmt.Errorf("writable mount %q exposes trusted host OpenCode provider configuration", directory)
			}
		}
	}

	for index := range snapshots {
		snapshot := snapshots[index].HostPath

		source, sourceErr := canonicalNetworkPath(snapshot)
		if sourceErr != nil {
			return sourceErr
		}

		for _, private := range protected {
			if networkPathsContain(private, source) || networkPathsContain(source, private) || sameNetworkFile(private, snapshot) {
				return fmt.Errorf("snapshot %q exposes host-only image data, network credentials or CA material", snapshot)
			}
		}
	}

	return nil
}

func trustedOpenCodePaths(home string) ([]string, error) {
	defaults, override := openCodeConfigPaths(home)
	files := defaults[:]

	if filepath.IsAbs(override) {
		files = append(files, override)
	}

	// Protect both the directory entry (including a missing file or replaceable
	// symlink) and the destination read by the host.
	paths := make([]string, 0, 3*len(files))

	for _, filename := range files {
		parent, err := canonicalNetworkPath(filepath.Dir(filename))
		if err != nil {
			return nil, err
		}

		resolved, err := canonicalNetworkPath(filename)
		if err != nil {
			return nil, err
		}

		paths = append(paths, filename, filepath.Join(parent, filepath.Base(filename)), resolved)
	}

	return paths, nil
}

func piAgentDirectory(directory string) (string, error) {
	if directory == "~" || len(directory) > 1 && directory[0] == '~' && os.IsPathSeparator(directory[1]) {
		return pathutil.Host(directory)
	}

	if strings.HasPrefix(directory, "file://") {
		location, err := url.Parse(directory)
		if err != nil {
			return "", fmt.Errorf("invalid PI_CODING_AGENT_DIR file URL")
		}

		directory = location.Path

		if runtime.GOOS == "windows" {
			if location.Host != "" && !strings.EqualFold(location.Host, "localhost") {
				return `\\` + location.Host + filepath.FromSlash(directory), nil
			}

			directory = strings.TrimPrefix(directory, "/")
		}
	} else if runtime.GOOS == "windows" && strings.HasPrefix(directory, "/") && !strings.Contains(directory, `\`) {
		// Pi also accepts Git Bash, WSL and Cygwin drive paths.
		path := directory[1:]
		prefix, suffix, _ := strings.Cut(path, "/")

		if strings.EqualFold(prefix, "mnt") || strings.EqualFold(prefix, "cygdrive") {
			path = suffix
		}

		drive, rest, _ := strings.Cut(path, "/")
		if len(drive) == 1 && strings.ContainsAny(drive, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return drive + ":/" + rest, nil
		}
	}

	return directory, nil
}

func appendClientStores(paths []string, directory, override string, filenames ...string) []string {
	for _, filename := range filenames {
		paths = append(paths, filepath.Join(directory, filename))

		if override != "" && override != directory {
			paths = append(paths, filepath.Join(override, filename))
		}
	}

	return paths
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

	return resolveNetworkPath(absolute, 40)
}

func resolveNetworkPath(absolute string, links int) (string, error) {
	resolved, err := filepath.EvalSymlinks(absolute)
	if os.IsNotExist(err) {
		parent := filepath.Dir(absolute)
		if parent == absolute {
			return "", err
		}

		parent, err = resolveNetworkPath(parent, links)
		if err != nil {
			return "", err
		}

		resolved = filepath.Join(parent, filepath.Base(absolute))

		// EvalSymlinks stops at a missing target. A writable share could create it.
		target, linkErr := os.Readlink(resolved)
		if linkErr == nil {
			if links == 0 {
				return "", fmt.Errorf("too many symbolic links resolving %q", absolute)
			}

			if !filepath.IsAbs(target) {
				target = filepath.Join(parent, target)
			}

			return resolveNetworkPath(target, links-1)
		}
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
