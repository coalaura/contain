package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
)

type Temporary struct {
	Backing   string `yaml:"backing"`
	Size      string `yaml:"size,omitempty"`
	Directory string `yaml:"directory,omitempty"`
}

type plainTemporary Temporary

func (temporary *Temporary) UnmarshalYAML(data []byte) error {
	decoded := plainTemporary(*temporary)

	err := yaml.UnmarshalWithOptions(data, &decoded, yaml.Strict())
	if err != nil {
		return err
	}

	*temporary = Temporary(decoded)

	return nil
}

func (temporary Temporary) Validate() error {
	switch temporary.Backing {
	case "memory":
		_, err := temporary.Bytes()
		if err != nil {
			return err
		}
	case "guest", "host":
		if temporary.Size != "" {
			return errors.New("machine.tmp.size is supported only with memory backing")
		}
	default:
		return errors.New("machine.tmp.backing must be memory, guest or host")
	}

	if temporary.Directory != "" && temporary.Backing != "host" {
		return errors.New("machine.tmp.directory is supported only with host backing")
	}

	return nil
}

func (temporary Temporary) Bytes() (uint64, error) {
	text := temporary.Size
	scale := uint64(1)

	switch {
	case strings.HasSuffix(text, "KiB"):
		text = strings.TrimSuffix(text, "KiB")
		scale = 1 << 10
	case strings.HasSuffix(text, "MiB"):
		text = strings.TrimSuffix(text, "MiB")
		scale = 1 << 20
	case strings.HasSuffix(text, "GiB"):
		text = strings.TrimSuffix(text, "GiB")
		scale = 1 << 30
	case strings.HasSuffix(text, "K"):
		text = strings.TrimSuffix(text, "K")
		scale = 1 << 10
	case strings.HasSuffix(text, "M"):
		text = strings.TrimSuffix(text, "M")
		scale = 1 << 20
	case strings.HasSuffix(text, "G"):
		text = strings.TrimSuffix(text, "G")
		scale = 1 << 30
	}

	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil || value == 0 || value > math.MaxInt64/scale {
		return 0, fmt.Errorf("machine.tmp.size %q must be a positive whole number of bytes, optionally suffixed with K, M, G, KiB, MiB or GiB", temporary.Size)
	}

	return value * scale, nil
}
