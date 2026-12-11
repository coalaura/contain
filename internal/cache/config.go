package cache

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/coalaura/contain/internal/pathutil"
	"github.com/goccy/go-yaml"
)

type Size string

type Policy struct {
	Enabled    bool `yaml:"enabled"`
	MaxSize    Size `yaml:"max_size"`
	TargetSize Size `yaml:"target_size"`
}

type Types struct {
	Go   Policy `yaml:"go"`
	Zig  Policy `yaml:"zig"`
	Rust Policy `yaml:"rust"`
}

type Config struct {
	Enabled  bool   `yaml:"enabled"`
	Interval string `yaml:"interval"`
	Types    Types  `yaml:"types"`
}

type plainConfig Config

type StartupConfig struct {
	Config
	Maintained bool
}

type Store struct {
	Name   string
	Path   string
	Policy Policy
}

func (size Size) Resolve(capacity uint64) (uint64, error) {
	value, scale, percentage, err := size.parse()
	if err != nil {
		return 0, err
	}

	if percentage {
		scale = float64(capacity) / 100
	}

	bytes := value * scale
	if bytes >= math.Exp2(64) {
		return 0, fmt.Errorf("size %q overflows bytes", size)
	}

	return uint64(bytes), nil
}

func (size Size) parse() (float64, float64, bool, error) {
	text := string(size)
	suffix := ""
	scale := float64(1)
	percentage := false

	switch {
	case strings.HasSuffix(text, "GiB"):
		suffix = "GiB"
		scale = 1 << 30
	case strings.HasSuffix(text, "MiB"):
		suffix = "MiB"
		scale = 1 << 20
	case strings.HasSuffix(text, "%"):
		suffix = "%"
		percentage = true
	default:
		return 0, 0, false, fmt.Errorf("size %q must use MiB, GiB or %%", size)
	}

	number := strings.TrimSuffix(text, suffix)

	for _, character := range number {
		if (character < '0' || character > '9') && character != '.' {
			return 0, 0, false, fmt.Errorf("invalid size %q", size)
		}
	}

	value, err := strconv.ParseFloat(number, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || (percentage && value > 100) {
		return 0, 0, false, fmt.Errorf("invalid size %q", size)
	}

	if !percentage && (value*scale < 1 || value*scale >= math.Exp2(64)) {
		return 0, 0, false, fmt.Errorf("size %q is outside the supported byte range", size)
	}

	return value, scale, percentage, nil
}

func (policy Policy) Limits(capacity uint64) (uint64, uint64, error) {
	maximum, err := policy.MaxSize.Resolve(capacity)
	if err != nil {
		return 0, 0, err
	}

	target, err := policy.TargetSize.Resolve(capacity)
	if err != nil {
		return 0, 0, err
	}

	if target == 0 || target >= maximum {
		return 0, 0, fmt.Errorf("target_size must resolve to more than zero and less than max_size")
	}

	return maximum, target, nil
}

func (config *Config) UnmarshalYAML(data []byte) error {
	// Decode into the current values so nested, partial overrides retain defaults.
	decoded := plainConfig(*config)

	err := yaml.UnmarshalWithOptions(data, &decoded, yaml.Strict())
	if err != nil {
		return err
	}

	*config = Config(decoded)

	return nil
}

func (config Config) Stores() [3]Store {
	return [3]Store{
		{Name: "go", Path: "/root/.cache/go-build", Policy: config.Types.Go},
		{Name: "zig", Path: "/root/.cache/zig", Policy: config.Types.Zig},
		{Name: "rust", Path: "/root/.cargo", Policy: config.Types.Rust},
	}
}

func (config Config) Validate() error {
	interval, err := time.ParseDuration(config.Interval)
	if err != nil || interval < time.Minute {
		return fmt.Errorf("machine.cache.interval must be a duration of at least 1m")
	}

	stores := config.Stores()

	for _, store := range stores {
		maximum, maxScale, maxPercent, err := store.Policy.MaxSize.parse()
		if err != nil {
			return fmt.Errorf("machine.cache.types.%s.max_size: %w", store.Name, err)
		}

		target, targetScale, targetPercent, err := store.Policy.TargetSize.parse()
		if err != nil {
			return fmt.Errorf("machine.cache.types.%s.target_size: %w", store.Name, err)
		}

		if maxPercent == targetPercent && target*targetScale >= maximum*maxScale {
			return fmt.Errorf("machine.cache.types.%s: target_size must be less than max_size", store.Name)
		}
	}

	return nil
}

func (config Config) ValidatePaths(paths []string, setting string) error {
	if !config.Enabled {
		return nil
	}

	stores := config.Stores()

	for _, store := range stores {
		if !store.Policy.Enabled {
			continue
		}

		for _, path := range paths {
			if store.overlaps(path) {
				return fmt.Errorf("%s: %q overlaps enabled %s cache at %s", setting, path, store.Name, store.Path)
			}
		}
	}

	return nil
}

func (store Store) overlaps(guestPath string) bool {
	if store.Name != "rust" {
		return pathutil.GuestWithin(guestPath, store.Path) || pathutil.GuestWithin(store.Path, guestPath)
	}

	paths := [...]string{"/root/.cargo/registry/cache", "/root/.cargo/registry/src", "/root/.cargo/git/checkouts", "/root/.cargo/.package-cache-mutate", "/root/.cargo/.package-cache"}

	for _, path := range paths {
		if pathutil.GuestWithin(guestPath, path) || pathutil.GuestWithin(path, guestPath) {
			return true
		}
	}

	return false
}

func DefaultConfig() Config {
	return Config{
		Enabled:  true,
		Interval: "1h",
		Types: Types{
			Go:   Policy{Enabled: true, MaxSize: "20%", TargetSize: "15%"},
			Zig:  Policy{Enabled: true, MaxSize: "5%", TargetSize: "3%"},
			Rust: Policy{Enabled: true, MaxSize: "10%", TargetSize: "7%"},
		},
	}
}
