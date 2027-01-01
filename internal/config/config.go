package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/memory"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/coalaura/contain/internal/snapshot"

	"github.com/goccy/go-yaml"
)

type Login struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type Machine struct {
	GPU       bool   `yaml:"-" json:",omitempty"`
	Directory string `yaml:"-" json:"-"`
	Disk      string `yaml:"-" json:"-"`
	Initrd    string `yaml:"-" json:"-"`
	Kernel    string `yaml:"-" json:"-"`

	Processors         int               `yaml:"processors"`
	Memory             int               `yaml:"memory"`
	Filesystem         string            `yaml:"filesystem"`
	DiskWarningPercent int               `yaml:"disk_warning_percent"`
	Command            string            `yaml:"command"`
	Clean              []string          `yaml:"clean"`
	Tmp                Temporary         `yaml:"tmp"`
	Cache              cache.Config      `yaml:"cache"`
	Login              Login             `yaml:"login"`
	Network            network.Config    `yaml:"network"`
	DNS                network.DNSConfig `yaml:"dns"`
}

type Shared struct {
	Enabled   bool   `yaml:"enabled"`
	Directory string `yaml:"directory,omitempty"`
}

type Config struct {
	Machine   Machine           `yaml:"machine"`
	Logs      sessionlog.Config `yaml:"logs"`
	Shared    Shared            `yaml:"shared"`
	Mounts    []mount.Config    `yaml:"mounts"`
	Snapshots []snapshot.Config `yaml:"snapshots"`
}

var (
	maxProcs  = runtime.GOMAXPROCS(0)
	maxMem, _ = memory.Available()
)

func (machine *Machine) ValidateFilesystem() error {
	if machine.Filesystem != "virtiofs" && machine.Filesystem != "fuse" {
		return errors.New("machine.filesystem must be virtiofs or fuse")
	}

	return nil
}

func (shared Shared) Resolve(dataDirectory string) (string, error) {
	if !shared.Enabled {
		return "", nil
	}

	if shared.Directory == "" {
		return filepath.Join(dataDirectory, "shared"), nil
	}

	if !filepath.IsAbs(shared.Directory) && shared.Directory[0] != '~' {
		return "", errors.New("shared.directory must be an absolute path or start with ~/")
	}

	directory, err := pathutil.Host(shared.Directory)
	if err != nil {
		return "", fmt.Errorf("shared.directory: %w", err)
	}

	return directory, nil
}

func (c *Config) Init(paths *Paths, name string) error {
	err := image.ValidateName(name)
	if err != nil {
		return err
	}

	err = c.Machine.ValidateFilesystem()
	if err != nil {
		return err
	}

	logErr := c.Logs.Validate()
	if logErr != nil {
		return logErr
	}

	tmpErr := c.Machine.Tmp.Validate()
	if tmpErr != nil {
		return tmpErr
	}

	if c.Machine.Tmp.Directory != "" {
		c.Machine.Tmp.Directory, tmpErr = pathutil.Host(c.Machine.Tmp.Directory)
		if tmpErr != nil {
			return fmt.Errorf("machine.tmp.directory: %w", tmpErr)
		}
	}

	cacheErr := c.Machine.Cache.Validate()
	if cacheErr != nil {
		return cacheErr
	}

	cacheErr = c.Machine.Cache.ValidatePaths(c.Machine.Clean, "machine.clean")
	if cacheErr != nil {
		return cacheErr
	}

	networkErr := c.Machine.Network.Validate()
	if networkErr != nil {
		return networkErr
	}

	dnsErr := c.Machine.DNS.Validate()
	if dnsErr != nil {
		return dnsErr
	}

	// validate processor count
	if c.Machine.Processors > maxProcs {
		return fmt.Errorf("machine.processors can be at most %d", maxProcs)
	} else if c.Machine.Processors < 1 {
		return errors.New("machine.processors has to be 1 or more")
	}

	// validate memory size
	if c.Machine.Memory > int(maxMem) {
		return fmt.Errorf("machine.memory can be at most %dG", maxMem)
	} else if c.Machine.Memory < 1 {
		return errors.New("machine.memory has to be 1G or more")
	}

	if c.Machine.DiskWarningPercent < 0 || c.Machine.DiskWarningPercent > 100 {
		return errors.New("machine.disk_warning_percent must be between 0 and 100 (0 disables warnings)")
	}

	// validate guest image files
	directory := filepath.Join(paths.ImagesDirectory, name)
	disk := filepath.Join(directory, "disk.raw")
	initrd := filepath.Join(directory, "initramfs-virt")
	kernel := filepath.Join(directory, "vmlinuz-virt")

	err = pathutil.FilesExist(disk, initrd, kernel)
	if err != nil {
		return fmt.Errorf("image %q: %w", name, err)
	}

	c.Machine.Directory = directory
	c.Machine.Disk = disk
	c.Machine.Initrd = initrd
	c.Machine.Kernel = kernel

	return nil
}

func (c *Config) Store(paths *Paths) error {
	var (
		buffer   bytes.Buffer
		comments = yaml.CommentMap{
			"$.logs":              {yaml.HeadComment("", " session logs keep the current file and one previous file")},
			"$.logs.max_size_mib": {yaml.HeadComment(" maximum size per log file in MiB (1-1024)")},

			"$.machine":                      {yaml.HeadComment(" VM settings shared by all images")},
			"$.machine.processors":           {yaml.HeadComment(" amount of processors to assign to the vm")},
			"$.machine.memory":               {yaml.HeadComment(" amount of memory to assign to the vm (in GiB)")},
			"$.machine.filesystem":           {yaml.HeadComment(" live host mounts: virtiofs (default) or fuse over VSOCK")},
			"$.machine.disk_warning_percent": {yaml.HeadComment(" warn at this disk usage percentage on session start, join and VM shutdown (1-100); 0 disables")},
			"$.machine.command":              {yaml.HeadComment(" optional single-line shell command in /workspace/{basename}; ends the session on exit (skipped with --shell or --gui)")},
			"$.machine.clean":                {yaml.HeadComment(" guest directories cleared offline before startup; defaults to [/tmp], [] disables; skipped with --temporary")},
			"$.machine.tmp":                  {yaml.HeadComment(" private /tmp per session; disk-backed directories are removed after use")},
			"$.machine.tmp.backing":          {yaml.HeadComment(" guest (default), memory (requires size, e.g. 2G), or host (optional directory)", " size is supported only for memory; directory only for host")},
			"$.machine.tmp.size":             {yaml.HeadComment(" per-session memory limit in bytes or with a K, M, G, KiB, MiB or GiB suffix")},
			"$.machine.tmp.directory":        {yaml.HeadComment(" host parent directory for private /tmp directories (default: image directory)")},
			"$.machine.cache":                {yaml.HeadComment(" size-aware guest cache maintenance; omitted values retain defaults")},
			"$.machine.cache.enabled":        {yaml.HeadComment(" enable cache maintenance for all enabled types")},
			"$.machine.cache.interval":       {yaml.HeadComment(" check Go and Cargo caches at this interval (minimum 1m); Zig is checked only at boot")},
			"$.machine.cache.types":          {yaml.HeadComment(" sizes accept MiB, GiB or a percentage of guest filesystem capacity", " above max_size, cleanup aims to reduce the cache to target_size (must be below max_size)", " per-type enabled: false disables maintenance; only in-guest cleanup protects recent entries")},
			"$.machine.cache.types.go":       {yaml.HeadComment(" Go build cache in /root/.cache/go-build")},
			"$.machine.cache.types.zig":      {yaml.HeadComment(" Zig global cache in /root/.cache/zig")},
			"$.machine.cache.types.rust":     {yaml.HeadComment(" Cargo registry cache, sources and Git checkouts under /root/.cargo")},

			"$.machine.login":          {yaml.HeadComment("", " credentials for the guest console")},
			"$.machine.login.username": {yaml.HeadComment(" guest console login username")},
			"$.machine.login.password": {yaml.HeadComment(" guest console login password")},

			"$.machine.network":                {yaml.HeadComment("", " guest network access and port forwarding")},
			"$.machine.network.mode":           {yaml.HeadComment(" open (no IP/domain rules), isolated (IP/domain rules) or closed (guest loopback only)")},
			"$.machine.network.default":        {yaml.HeadComment(" action for unmatched IPs and DNS names in isolated mode: allow or deny")},
			"$.machine.network.allow":          {yaml.HeadComment(" IP addresses, CIDRs or exact domain names allowed in isolated mode")},
			"$.machine.network.deny":           {yaml.HeadComment(" IP addresses, CIDRs or exact domain names blocked in isolated mode; overrides allow")},
			"$.machine.network.credentials":    {yaml.HeadComment(" none (default), opencode, or a provider map such as {openai: opencode, anthropic: env} in isolated/open mode")},
			"$.machine.network.allow_loopback": {yaml.HeadComment(" allow host addresses, including loopback; still subject to network rules")},
			"$.machine.network.allow_lan":      {yaml.HeadComment(" allow private and directly connected networks; still subject to network rules")},
			"$.machine.network.ports":          {yaml.HeadComment(" requested by each session: '[HOST_IP:]HOST:GUEST[/tcp|udp]'; default host 127.0.0.1, protocol tcp", " use --publish for different host bindings in concurrent sessions")},

			"$.machine.dns":           {yaml.HeadComment("", " upstream resolvers for guest DNS queries")},
			"$.machine.dns.primary":   {yaml.HeadComment(" host resolver upstream: IP:port, domain:port or https://... DoH URL")},
			"$.machine.dns.secondary": {yaml.HeadComment(" fallback DNS upstream; empty disables fallback")},

			"$.shared":           {yaml.HeadComment("", " read/write /shared across all images and sessions", " optional directory: absolute host path or ~/... (default ~/.local/contain/shared)")},
			"$.shared.enabled":   {yaml.HeadComment(" mount /shared by default; use --no-shared to skip it for one session")},
			"$.shared.directory": {yaml.HeadComment(" host directory mounted at /shared")},

			"$.mounts":    {yaml.HeadComment("", " additional mounts: host, guest and optional readonly (default false)", " guest: a directory beneath /projects, ~/.config or ~/.local; nested paths are allowed", " writable lists existing relative subdirectories exported read/write; requires readonly: true")},
			"$.snapshots": {yaml.HeadComment("", " files or directories copied once per session: host and guest (absolute path or ~/...; guest ~ means /root)", " directory snapshots replace the entire guest destination; file copies are private (0600)", " destinations overlapping host mounts or other snapshots are rejected")},
		}
	)

	err := yaml.NewEncoder(&buffer, yaml.WithComment(comments)).Encode(c)
	if err != nil {
		return err
	}

	body := bytes.ReplaceAll(buffer.Bytes(), []byte("#\n"), []byte("\n"))

	return os.WriteFile(paths.ConfigFile, body, 0600)
}

func Default() *Config {
	return &Config{
		Machine: Machine{
			Processors:         max(1, min(4, maxProcs-2)),
			Memory:             max(1, min(8, int(maxMem)-2)),
			Filesystem:         "virtiofs",
			DiskWarningPercent: 85,
			Clean:              []string{"/tmp"},
			Tmp:                Temporary{Backing: "guest"},
			Cache:              cache.DefaultConfig(),
			Network:            network.DefaultConfig(),
			DNS:                network.DefaultDNSConfig(),
			Login: Login{
				Username: "root",
				Password: "alpine",
			},
		},
		Logs: sessionlog.Config{
			MaxSizeMiB: sessionlog.DefaultMaxSizeMiB,
		},
		Shared:    Shared{Enabled: true},
		Mounts:    []mount.Config{},
		Snapshots: []snapshot.Config{},
	}
}

func Load(paths *Paths, name string) (*Config, error) {
	cfg := Default()

	file, err := os.OpenFile(paths.ConfigFile, os.O_RDONLY, 0)
	if err == nil {
		defer file.Close()

		info, err := file.Stat()
		if err != nil {
			return nil, err
		}

		if info.Mode() != 0600 {
			err = os.Chmod(paths.ConfigFile, 0600)
			if err != nil {
				return nil, err
			}
		}

		err = yaml.NewDecoder(file, yaml.Strict()).Decode(cfg)
		if errors.Is(err, io.EOF) {
			// The decoder clears the destination for empty or comment-only files.
			cfg = Default()
		} else if err != nil {
			return nil, err
		}
	} else {
		if !os.IsNotExist(err) {
			return nil, err
		}

		err = cfg.Store(paths)
		if err != nil {
			return nil, err
		}
	}

	err = cfg.Init(paths, name)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}
