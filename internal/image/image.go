package image

import (
	"fmt"
	"os"
	"path/filepath"
)

const DefaultName = "alpine"

func ValidateName(name string) error {
	if name == "" || len(name) > 255 || !filepath.IsLocal(name) {
		return fmt.Errorf("invalid image name %q", name)
	}

	for index := range len(name) {
		character := name[index]

		letter := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		digit := character >= '0' && character <= '9'
		separator := index > 0 && (character == '-' || character == '_')

		if !letter && !digit && !separator {
			return fmt.Errorf("invalid image name %q: use letters, digits, hyphens or underscores, starting with a letter or digit", name)
		}
	}

	return nil
}

func Directory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, ".local", "contain", "images"), nil
}
