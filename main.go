package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	imagecreate "github.com/coalaura/contain/internal/create"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/snapshot"
	"github.com/coalaura/plain/minimal"
	"github.com/urfave/cli/v3"
)

const (
	defaultDiskSize = "16G"
	createUsage     = "contain create [--image NAME] [--size " + defaultDiskSize + "] [--kernel lts|virt|stable] [--tools] [--agents NAME[,NAME...]]"
)

var (
	paths  *appconfig.Paths
	config *appconfig.Config

	version = "dev"
	log     = minimal.New(minimal.ToStdErr())
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == viewerArgument {
		err := viewDesktop()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(os.Args) > 1 && os.Args[1] == imageSupervisorArgument {
		err := initializeImageSupervisor()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	if len(os.Args) > 1 && os.Args[1] == supervisorArgument {
		err := initializeSupervisor()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			os.Exit(1)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	if session != nil {
		context.AfterFunc(ctx, session.requestShutdown)
		ctx = session.ctx

		defer session.close()
	}

	mountFlag := &cli.StringSliceFlag{
		Name:    "mount",
		Aliases: []string{"m"},
		Usage:   "Add a session mount: HOST[:NAME][:ro|rw] (repeatable; name defaults to the directory basename)",
	}

	mountFlag.SetStringer(func(cli.Flag) string {
		return cli.FlagNamePrefixer(mountFlag.Names(), "SPEC") + "\t" + mountFlag.Usage
	})

	cmd := &cli.Command{
		Name:            "contain",
		Usage:           "Run tools and agents in an isolated Linux workspace",
		UsageText:       "contain [run] [options]\n" + guiUsage + "\n" + statusUsage + "\n" + stopUsage + "\n" + logsUsage + "\n" + createUsage + "\ncontain resize [--image NAME] --size SIZE\ncontain repair [--image NAME] [--yes]\ncontain clean [--image NAME]\ncontain list\ncontain remove NAME",
		Version:         version,
		HideHelpCommand: true,
		DefaultCommand:  "run",
		Commands: []*cli.Command{
			{
				Name:                      "run",
				Usage:                     "Run tools and agents in an isolated Linux workspace (default)",
				UsageText:                 "contain [run] [options]",
				DisableSliceFlagSeparator: true,
				Flags: []cli.Flag{
					imageFlag(),
					&cli.BoolFlag{
						Name:  "gpu",
						Usage: "Enable experimental Vulkan and OpenGL for this VM (Windows amd64, trusted workloads only)",
					},
					&cli.BoolFlag{
						Name:  "gui",
						Usage: "Open a desktop and start a shell unless --run is specified",
					},
					&cli.BoolFlag{
						Name:    "plain",
						Aliases: []string{"p"},
						Usage:   "Start a shell at / without session mounts or a startup command",
					},
					&cli.BoolFlag{
						Name:    "shell",
						Aliases: []string{"s"},
						Usage:   "Start a shell instead of the configured command",
					},
					&cli.StringFlag{
						Name:    "run",
						Aliases: []string{"r"},
						Usage:   "Run `command` instead of the configured command",
					},
					mountFlag,
					&cli.StringFlag{
						Name:    "filesystem",
						Aliases: []string{"fs"},
						Usage:   "Override machine.filesystem for live host mounts: virtiofs (default) or fuse over VSOCK; must match a running VM",
					},
					&cli.BoolFlag{
						Name:  "readonly",
						Usage: "Mount the workspace read-only",
					},
					&cli.BoolFlag{
						Name:  "no-shared",
						Usage: "Skip the global read/write /shared mount for this session",
					},
					&cli.StringSliceFlag{
						Name:    "publish",
						Aliases: []string{"forward"},
						Usage:   "Publish a guest port: [HOST_IP:]HOST:GUEST[/tcp|udp] (repeatable; host defaults to 127.0.0.1)",
					},
					&cli.BoolFlag{
						Name:    "temporary",
						Aliases: []string{"t", "temp"},
						Usage:   "Discard guest disk changes on exit using a memory-backed layer",
					},
					&cli.BoolFlag{
						Name:    "dry-run",
						Aliases: []string{"d", "dry"},
						Usage:   "Preview mounts and hidden guest files, snapshots, ports, disk mode and command without starting the VM",
					},
				},
				Action: run,
			},
			{
				Name:      "gui",
				Usage:     "Open the desktop of an active persistent session",
				UsageText: guiUsage,
				Flags:     []cli.Flag{managedImageFlag()},
				Action:    attachDesktop,
			},
			{
				Name:      "status",
				Usage:     "List running VMs and their sessions",
				UsageText: statusUsage,
				Flags:     []cli.Flag{managedImageFlag()},
				Action:    status,
			},
			{
				Name:      "stop",
				Usage:     "Gracefully stop a session by unique ID prefix or all sessions on an image",
				UsageText: stopUsage,
				Flags:     []cli.Flag{managedImageFlag()},
				Action:    stopSession,
			},
			{
				Name:      "logs",
				Usage:     "List saved logs or read one by VM or session ID prefix",
				UsageText: logsUsage,
				Description: `Network filters imply --type network and require a VM ID. Combine --denied and --failed to see either outcome.

   contain logs --session 5d7493 --denied a3b8f1
   contain logs --failed --tail 20 --follow a3b8f1`,
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "type",
						Usage: "Log `TYPE`: vm (default for VM IDs), terminal (default for session IDs), network or health",
					},
					&cli.StringFlag{
						Name:  "session",
						Usage: "Show network events matching a session `ID` or prefix",
					},
					&cli.BoolFlag{
						Name:  "denied",
						Usage: "Show network policy and credential endpoint denials",
					},
					&cli.BoolFlag{
						Name:  "failed",
						Usage: "Show network failures, drops, cancellations and HTTP 4xx/5xx replies",
					},
					&cli.IntFlag{
						Name:        "tail",
						Aliases:     []string{"n"},
						Usage:       "Print the last `N` matching lines",
						DefaultText: "all retained output",
					},
					&cli.BoolFlag{
						Name:    "follow",
						Aliases: []string{"f"},
						Usage:   "Continue printing new output through rotation until interrupted",
					},
				},
				Action: logs,
			},
			{
				Name:      "create",
				Usage:     "Create an Alpine Linux guest image",
				UsageText: createUsage,
				Flags: []cli.Flag{
					imageFlag(),
					&cli.StringFlag{
						Name:    "size",
						Aliases: []string{"s"},
						Usage:   "Disk size in bytes or with a K, M, G or T suffix (binary units; minimum 512M)",
						Value:   defaultDiskSize,
					},
					&cli.StringFlag{
						Name:  "kernel",
						Usage: "Alpine kernel variation: lts (general-purpose), virt (VM-optimized), or stable (newer kernel from edge)",
						Value: imagecreate.DefaultKernel,
					},
					&cli.BoolFlag{
						Name:    "tools",
						Aliases: []string{"t"},
						Usage:   "Install common development tools and dependencies in the image",
					},
					&cli.StringSliceFlag{
						Name:   "agents",
						Usage:  "Install coding agents (comma-separated: opencode, codex, claude, pi); works with or without --tools",
						Config: cli.StringConfig{TrimSpace: true},
					},
				},
				Action: create,
			},
			{
				Name:      "resize",
				Usage:     "Grow or shrink an offline ext4 guest disk in a temporary recovery VM",
				UsageText: "contain resize [--image NAME] --size SIZE",
				Flags: []cli.Flag{
					imageFlag(),
					&cli.StringFlag{
						Name:     "size",
						Aliases:  []string{"s"},
						Usage:    "New disk size in bytes or with a K, M, G or T suffix (binary units; minimum 512M)",
						Required: true,
					},
				},
				Action: resize,
			},
			{
				Name:      "repair",
				Usage:     "Repair an offline ext4 guest disk in a temporary recovery VM",
				UsageText: "contain repair [--image NAME] [--yes]",
				Flags: []cli.Flag{
					imageFlag(),
					&cli.BoolFlag{
						Name:    "yes",
						Aliases: []string{"y"},
						Usage:   "Answer yes to all filesystem repairs, including potentially destructive ones (default: safe repairs only)",
					},
				},
				Action: repair,
			},
			{
				Name:      "clean",
				Usage:     "Clear guest caches and temporary files, then reclaim unused disk allocation without a VM",
				UsageText: "contain clean [--image NAME]",
				Flags:     []cli.Flag{imageFlag()},
				Action:    clean,
			},
			{
				Name:      "list",
				Usage:     "List images and their size",
				UsageText: "contain list",
				Action:    listImages,
			},
			{
				Name:      "remove",
				Usage:     "Permanently delete an image after confirming its name",
				UsageText: "contain remove NAME",
				Action:    removeImage,
			},
		},
	}

	err := cmd.Run(ctx, os.Args)

	if session != nil {
		session.close()
		err = errors.Join(session.failure, err)
	}

	exitCode := 0
	guestExit, guestExited := errors.AsType[guestExitError](err)

	if errors.Is(err, errFuseShutdown) {
		reportSessionError(err)
		exitCode = 1
	} else if session != nil && session.failure != nil {
		reportSessionError(session.failure)
		exitCode = 1
	} else if errors.Is(err, context.Canceled) {
		reportSessionError(err)
		exitCode = 1
	} else if guestExited {
		exitCode = int(guestExit)
	} else if err != nil {
		reportSessionError(err)
		exitCode = 1
	}

	if session != nil {
		session.stdout.flush()
		session.stderr.flush()
	}

	os.Exit(exitCode)
}

func run(ctx context.Context, command *cli.Command) error {
	start := time.Now()

	if session == nil && command.Bool("temporary") && !command.Bool("dry-run") {
		return runFrontend(ctx)
	}

	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	plain := command.Bool("plain")
	if !plain && command.Bool("shell") && command.IsSet("run") {
		return errors.New("--shell and --run cannot be used together")
	}

	imageName := command.String("image")

	err := image.ValidateName(imageName)
	if err != nil {
		return err
	}

	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	timer.Step("Resolving paths...")

	paths, err = appconfig.ResolvePaths()
	if err != nil {
		return err
	}

	timer.Step("Loading configuration...")

	config, err = appconfig.Load(paths, imageName)
	if err != nil {
		return err
	}

	timer.Step("Preparing session...")

	config.Machine.GPU = command.Bool("gpu")
	if config.Machine.GPU && (runtime.GOOS != "windows" || runtime.GOARCH != "amd64") {
		return errors.New("--gpu requires a Windows amd64 host")
	}

	if command.IsSet("filesystem") {
		config.Machine.Filesystem = command.String("filesystem")

		err = config.Machine.ValidateFilesystem()
		if err != nil {
			return fmt.Errorf("--filesystem: %w", err)
		}
	}

	if plain && command.Bool("temporary") {
		config.Machine.Clean = nil
	}

	config.Machine.Network.Ports = append(config.Machine.Network.Ports, command.StringSlice("publish")...)

	ports, err := config.Machine.Network.ResolvePorts()
	if err != nil {
		return err
	}

	var (
		mounts         []mount.Mount
		shared         string
		snapshots      []snapshot.Snapshot
		startupCommand string
	)

	if !plain {
		err = validateShellCommand(config.Machine.Command)
		if err != nil {
			return fmt.Errorf("machine.command %w", err)
		}

		mountValues := command.StringSlice("mount")
		additionalMounts := make([]mount.Config, len(mountValues))

		for index, value := range mountValues {
			additionalMounts[index], err = mount.Parse(value)
			if err != nil {
				return fmt.Errorf("--mount %q: %w", value, err)
			}
		}

		if !command.Bool("no-shared") {
			shared, err = config.Shared.Resolve(paths.DataDirectory)
			if err != nil {
				return err
			}
		}

		mounts, err = mount.Resolve(config.Mounts, paths.WorkingDirectory, shared, additionalMounts...)
		if err != nil {
			return err
		}

		mounts[0].Readonly = command.Bool("readonly")

		snapshots, err = snapshot.Resolve(config.Snapshots, mounts)
		if err != nil {
			return err
		}

		startupCommand = config.Machine.Command

		if command.IsSet("run") {
			startupCommand = command.String("run")
		} else if command.Bool("shell") || command.Bool("gui") {
			startupCommand = ""
		}

		err = validateShellCommand(startupCommand)
		if err != nil {
			return fmt.Errorf("startup command %w", err)
		}
	}

	temporary := command.Bool("temporary")
	if plain && !temporary {
		snapshots, err = snapshot.Resolve(config.Snapshots, nil)
		if err != nil {
			return err
		}
	}

	err = validateNetworkShares(mounts, snapshots)
	if err != nil {
		return err
	}

	err = validateStartupClean(config.Machine.Clean, mounts)
	if err != nil {
		return err
	}

	if command.Bool("dry-run") {
		timer.Done()

		if config.Machine.GPU {
			fmt.Fprintln(command.Writer, "GPU: virtio-gpu (Gfxstream Vulkan and Zink OpenGL)")
		}

		if command.Bool("gui") {
			if config.Machine.GPU {
				fmt.Fprintln(command.Writer, "Desktop: private X11 display :0 (GPU clients, CPU presentation)")
			} else {
				fmt.Fprintln(command.Writer, "Desktop: private X11 display :0 (software rendering)")
			}
		}

		return printDryRun(command.Writer, config.Machine.Disk, mounts, snapshots, ports, startupCommand, temporary, config.Machine.Clean)
	}

	if shared != "" {
		err = os.MkdirAll(shared, 0700)
		if err != nil {
			return fmt.Errorf("create shared directory: %w", err)
		}
	}

	timer.Done()

	if session != nil {
		session.plain = plain
		session.gui = command.Bool("gui")
	}

	if imageOwner != nil {
		return runImageOwner(ctx, mounts, snapshots)
	}

	if !temporary {
		return runPersistentFrontend(ctx, mounts, snapshots, startupCommand, start, command.Bool("gui"))
	}

	owner := &imageSupervisor{stopped: make(chan struct{})}

	err = owner.run(ctx, mounts, snapshots, startupCommand, temporary)
	if err != nil {
		return err
	}

	log.Writeln("")
	log.Infoln("Session ended.")

	return nil
}

func printDryRun(output io.Writer, diskPath string, mounts []mount.Mount, snapshots []snapshot.Snapshot, ports []network.Port, command string, temporary bool, directories []string) error {
	inspections := mount.InspectTargets(diskPath, mounts)
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)

	_, err := fmt.Fprintln(writer, "Mounts:\n  GUEST\tACCESS\tOVERRIDES FILES\tHOST")
	if err != nil {
		return err
	}

	if len(mounts) == 0 {
		_, err = fmt.Fprintln(writer, "  (none)")
		if err != nil {
			return err
		}
	}

	for index := range mounts {
		mount := &mounts[index]
		access := "read/write"

		if mount.Readonly {
			access = "read-only"
		}

		_, err = fmt.Fprintf(writer, "  %s\t%s\t%s\t%s\n", mount.GuestPath, access, inspections[index].Status, mount.HostPath)
		if err != nil {
			return err
		}
	}

	err = writer.Flush()
	if err != nil {
		return err
	}

	for index := range inspections {
		inspection := &inspections[index]
		if inspection.Err == nil {
			continue
		}

		_, err = fmt.Fprintf(output, "  Cannot inspect %s: %v\n", mounts[index].GuestPath, inspection.Err)
		if err != nil {
			return err
		}
	}

	if len(snapshots) > 0 {
		_, err = fmt.Fprintln(writer, "\nSnapshots (copied at startup):\n  GUEST\tHOST")
		if err != nil {
			return err
		}

		for index := range snapshots {
			snapshot := &snapshots[index]

			_, err = fmt.Fprintf(writer, "  %s\t%s\n", snapshot.GuestPath, snapshot.HostPath)
			if err != nil {
				return err
			}
		}

		err = writer.Flush()
		if err != nil {
			return err
		}
	}

	_, err = fmt.Fprintln(writer, "\nPublished ports:\n  HOST\tGUEST\tPROTOCOL")
	if err != nil {
		return err
	}

	if len(ports) == 0 {
		_, err = fmt.Fprintln(writer, "  (none)")
		if err != nil {
			return err
		}
	}

	for _, port := range ports {
		_, err = fmt.Fprintf(writer, "  %s\t%d\t%s\n", port.Host, port.Guest, port.Protocol)
		if err != nil {
			return err
		}
	}

	err = writer.Flush()
	if err != nil {
		return err
	}

	if command == "" {
		command = "(interactive shell)"
	}

	diskMode := "persistent"

	if temporary {
		diskMode = "temporary (memory-backed; changes discarded on exit)"
	}

	directory := "/"

	if len(mounts) > 0 {
		directory = mounts[0].GuestPath
	}

	_, err = fmt.Fprintf(output, "\nDisk:\n  %s\n\nFilesystem:\n  %s\n\nCommand (in %s):\n  %s\n", diskMode, config.Machine.Filesystem, directory, command)
	if err != nil {
		return err
	}

	tmp := config.Machine.Tmp
	tmpDescription := tmp.Backing

	switch tmp.Backing {
	case "memory":
		tmpDescription += " (limit " + tmp.Size + " per session)"
	case "guest":
		tmpDescription += " (" + diskMode + ")"
	case "host":
		parent := tmp.Directory
		if parent == "" {
			parent = config.Machine.Directory
		}

		tmpDescription += " (private directories under " + parent + ")"
	}

	_, err = fmt.Fprintf(output, "\nPrivate /tmp:\n  %s\n", tmpDescription)
	if err != nil {
		return err
	}

	cleanup := strings.Join(directories, ", ")

	if temporary {
		cleanup = "(skipped for --temporary)"
	} else if len(directories) == 0 {
		cleanup = "(disabled)"
	}

	_, err = fmt.Fprintf(output, "\nStartup cleanup (offline, before boot):\n  %s\n", cleanup)
	if err != nil {
		return err
	}

	return printCachePolicy(output)
}

func printCachePolicy(output io.Writer) error {
	policy := config.Machine.Cache
	if !policy.Enabled {
		_, err := fmt.Fprintln(output, "\nGuest cache maintenance: disabled")
		return err
	}

	_, err := fmt.Fprintf(output, "\nGuest cache maintenance (boot, then every %s):\n", policy.Interval)
	if err != nil {
		return err
	}

	stores := policy.Stores()

	for _, store := range stores {
		if !store.Policy.Enabled {
			continue
		}

		schedule := "boot and periodic"

		if store.Name == "zig" {
			schedule = "boot only"
		}

		_, err = fmt.Fprintf(output, "  %s: %s -> %s (%s)\n", store.Name, store.Policy.MaxSize, store.Policy.TargetSize, schedule)
		if err != nil {
			return err
		}
	}

	return err
}
