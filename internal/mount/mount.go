package mount

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/coalaura/contain/internal/pathutil"
)

const (
	guestProjectsRoot = "/projects"
	guestConfigRoot   = pathutil.GuestHome + "/.config"
	guestLocalRoot    = pathutil.GuestHome + "/.local"
)

type Mount struct {
	Tag        string
	GuestPath  string
	HostPath   string
	ParentPath string
	Readonly   bool
}

func Validate(mounts []Mount) error {
	return validate(mounts, false)
}

func validate(mounts []Mount, allowMissingShared bool) error {
	if len(mounts) == 0 {
		return nil
	}

	if mounts[0].Tag != "workspace" || path.Dir(mounts[0].GuestPath) != "/workspace" {
		return errors.New("first guest mount must use tag \"workspace\" at a direct child of \"/workspace\"")
	}

	seenTags := make(map[string]bool, len(mounts))
	seenPaths := make(map[string]*Mount, len(mounts))

	for index := range mounts {
		mount := &mounts[index]

		if !validMountIdentifier(mount.Tag) {
			return fmt.Errorf("invalid virtio-fs tag %q", mount.Tag)
		}

		resolved, err := pathutil.Guest(mount.GuestPath)
		if err != nil || resolved != mount.GuestPath {
			return fmt.Errorf("invalid guest mount path %q", mount.GuestPath)
		}

		if mount.Tag == "shared" {
			if mount.GuestPath != "/shared" || mount.Readonly || mount.ParentPath != "" {
				return errors.New("shared mount must be read/write at /shared")
			}
		} else if mount.ParentPath == "" && index > 0 {
			allowed := strings.HasPrefix(mount.GuestPath, guestProjectsRoot+"/") || strings.HasPrefix(mount.GuestPath, guestConfigRoot+"/") || strings.HasPrefix(mount.GuestPath, guestLocalRoot+"/")
			if !allowed {
				return fmt.Errorf("additional guest mount path %q must be beneath /projects, ~/.config or ~/.local", mount.GuestPath)
			}
		}

		if seenTags[mount.Tag] {
			return fmt.Errorf("duplicate guest mount tag %q", mount.Tag)
		}

		if seenPaths[mount.GuestPath] != nil {
			return fmt.Errorf("duplicate guest mount path %q", mount.GuestPath)
		}

		if mount.ParentPath == "" {
			for previous := range index {
				other := &mounts[previous]
				if other.ParentPath != "" {
					continue
				}

				if pathutil.GuestWithin(mount.GuestPath, other.GuestPath) || pathutil.GuestWithin(other.GuestPath, mount.GuestPath) {
					return fmt.Errorf("overlapping guest mount paths %q and %q", other.GuestPath, mount.GuestPath)
				}
			}
		}

		if mount.ParentPath != "" {
			err := validateWritableMount(mount, seenPaths[mount.ParentPath])
			if err != nil {
				return err
			}

			for previous := range index {
				other := &mounts[previous]
				if other.ParentPath != mount.ParentPath {
					continue
				}

				if pathutil.GuestWithin(mount.GuestPath, other.GuestPath) || pathutil.GuestWithin(other.GuestPath, mount.GuestPath) {
					return fmt.Errorf("overlapping writable paths %q and %q", other.GuestPath, mount.GuestPath)
				}
			}
		}

		if mount.HostPath == "" || strings.ContainsAny(mount.HostPath, ",\x00") {
			return fmt.Errorf("invalid host path %q for virtio-fs tag %q: path must be nonempty and contain no commas or NUL", mount.HostPath, mount.Tag)
		}

		info, err := os.Stat(mount.HostPath)
		missingShared := allowMissingShared && mount.Tag == "shared" && os.IsNotExist(err)

		if err != nil && !missingShared {
			return fmt.Errorf("stat host path for virtio-fs tag %q: %w", mount.Tag, err)
		}

		if err == nil && !info.IsDir() {
			return fmt.Errorf("host path %q for virtio-fs tag %q is not a directory", mount.HostPath, mount.Tag)
		}

		seenTags[mount.Tag] = true
		seenPaths[mount.GuestPath] = mount
	}

	return nil
}

func validateWritableMount(mount, parent *Mount) error {
	if parent == nil || parent.ParentPath != "" || !parent.Readonly {
		return fmt.Errorf("writable mount %q requires a preceding read-only parent mount", mount.GuestPath)
	}

	if mount.Readonly {
		return fmt.Errorf("writable mount %q must be read/write", mount.GuestPath)
	}

	relative, found := strings.CutPrefix(mount.GuestPath, parent.GuestPath+"/")
	if !found {
		return fmt.Errorf("writable mount %q must be inside parent %q", mount.GuestPath, parent.GuestPath)
	}

	local, err := localWritablePath(relative)
	if err != nil {
		return err
	}

	expected := filepath.Join(parent.HostPath, local)
	if filepath.Clean(mount.HostPath) != expected {
		return fmt.Errorf("writable mount %q must export host subdirectory %q", mount.GuestPath, expected)
	}

	current := parent.HostPath

	for component := range strings.SplitSeq(relative, "/") {
		current = filepath.Join(current, component)

		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect writable host path %q: %w", current, err)
		}

		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("writable host path %q must be an existing directory without symbolic links", current)
		}
	}

	return nil
}

func localWritablePath(relative string) (string, error) {
	if relative == "." || strings.ContainsRune(relative, '\\') {
		return "", fmt.Errorf("invalid writable path %q: expected a relative directory path without traversal", relative)
	}

	for index := range len(relative) {
		if relative[index] < ' ' || relative[index] == '\x7f' {
			return "", fmt.Errorf("invalid writable path %q: control characters are unsupported", relative)
		}
	}

	local, err := filepath.Localize(relative)
	if err != nil {
		return "", fmt.Errorf("invalid writable path %q: %w", relative, err)
	}

	if filepath.Separator == '\\' {
		for component := range strings.SplitSeq(relative, "/") {
			// Win32 normalization must not turn a component into an alias or traversal.
			last := component[len(component)-1]
			if last == '.' || last == ' ' {
				return "", fmt.Errorf("invalid writable path %q: Windows directory names cannot end in dots or spaces", relative)
			}
		}
	}

	return local, nil
}

func validMountIdentifier(name string) bool {
	if name == "" {
		return false
	}

	for index := 0; index < len(name); index++ {
		character := name[index]

		letter := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		digit := character >= '0' && character <= '9'
		punctuation := character == '_' || character == '.' || character == '-'

		if !letter && !digit && !punctuation {
			return false
		}
	}

	return true
}
