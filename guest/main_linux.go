package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/opencode"
	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

func main() {
	if os.Getpid() == 1 && os.Args[0] == "/run/initdc" {
		bootGuest()

		return
	}

	if len(os.Args) == 1 && os.Args[0] == sessionInitName {
		err := sessionInit()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	arguments := os.Args[1:]
	if len(arguments) == 3 && arguments[0] == "--desktop-temporary" {
		err := temporaryDesktop(arguments[1], arguments[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 2 && arguments[0] == "--serve-desktop" {
		err := serveDesktop(arguments[1])
		if err != nil {
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 3 && arguments[0] == "--replace-directory" {
		err := replaceDirectory(arguments[1], arguments[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, "replace snapshot directory:", err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && arguments[0] == "--receive" {
		socket, err := connectGuestVSOCK(sessionwire.BootstrapPort, false)
		if err == nil {
			err = sessionwire.ReceiveBootstrap(socket, os.Stdout)
			socket.Close()
		}

		if err != nil {
			fmt.Fprintln(os.Stderr, "receive guest data:", err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 2 && arguments[0] == "--codex" {
		err := provisionCodex(arguments[1])
		if err != nil {
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && arguments[0] == "--opencode-timeout" {
		err := provisionWithTimeout()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && arguments[0] == "--opencode" {
		err := opencode.Provision(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && arguments[0] == "--disk-usage" {
		fmt.Println(guestDiskPercent())

		return
	}

	if len(arguments) == 1 && arguments[0] == "--serve-fuse" {
		err := runFuseHelper()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && arguments[0] == "--mounts" {
		err := setupTemporaryGuest()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) > 0 && arguments[0] == "--services" {
		err := startGuestServices(arguments[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) > 0 && arguments[0] == "--serve-cache" {
		err := runCacheHelper(slices.Contains(arguments, "--skip-cache-startup"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) > 0 && strings.HasPrefix(arguments[0], "--session") {
		err := runSessionHelper(arguments)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && arguments[0] == "--serve-health" {
		err := runHealthHelper()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			os.Exit(1)
		}

		return
	}

	if len(arguments) == 1 && (arguments[0] == "--network" || arguments[0] == "--serve-network") {
		err := runNetworkHelper(arguments[0] == "--serve-network")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			os.Exit(1)
		}

		return
	}

	serving := len(arguments) > 0 && arguments[0] == "--serve"

	if serving {
		arguments = arguments[1:]
	}

	controlPath := "/dev/ttyS1"
	terminalPath := "/dev/ttyS0"

	if len(arguments) == 2 {
		controlPath = arguments[0]
		terminalPath = arguments[1]
	} else if len(arguments) != 0 {
		fmt.Fprintln(os.Stderr, "usage: initdc [control-device terminal-device]")

		os.Exit(1)
	}

	var err error

	if serving {
		ready := os.NewFile(3, "ready")

		err = serveResize(controlPath, terminalPath, ready)
		if err != nil {
			fmt.Fprintln(ready, err)
		}

		ready.Close()
	} else {
		err = startGuestService("--serve", controlPath, terminalPath)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// The cache helper reports readiness after any startup pass. Individual
// eviction failures are logged and do not block sessions.
func startGuestServices(services []string) error {
	var (
		group     sync.WaitGroup
		cacheErr  error
		brokerErr error
	)

	if slices.Contains(services, "health") {
		group.Go(func() {
			err := startGuestService("--serve-health")
			if err != nil {
				fmt.Fprintln(os.Stderr, sessionwire.HealthErrorPrefix, err)
			}
		})
	}

	if slices.Contains(services, "cache") {
		group.Go(func() {
			if slices.Contains(services, "skip-cache-startup") {
				cacheErr = startGuestService("--serve-cache", "--skip-cache-startup")
			} else {
				cacheErr = startGuestService("--serve-cache")
			}
		})
	}

	index := slices.Index(services, "sessions")
	if index >= 0 {
		firstBus := "0"

		if index+1 < len(services) {
			firstBus = services[index+1]
		}

		brokerErr = startGuestService("--session-broker", firstBus)
	}

	group.Wait()

	return errors.Join(cacheErr, brokerErr)
}

func provisionWithTimeout() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Linux kills all descendants when the namespace's PID 1 exits, even
	// if OpenCode starts a new session or process group.
	command := exec.CommandContext(ctx, "/proc/self/exe", "--opencode")
	command.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID}
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr

	return command.Run()
}

func guestDiskPercent() int {
	var status unix.Statfs_t

	err := unix.Statfs("/", &status)
	if err != nil || status.Blocks == 0 || status.Bfree > status.Blocks {
		return 0
	}

	return int((status.Blocks - status.Bfree) * 100 / status.Blocks)
}

func startGuestService(arguments ...string) error {
	_, err := launchGuestService(nil, nil, arguments...)
	return err
}

func launchGuestService(input io.Reader, device *os.File, arguments ...string) (int, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return 0, err
	}

	defer reader.Close()
	defer writer.Close()

	// Re-exec in a new session without console input. The pipe reports startup
	// failures before the parent returns control to the guest login shell.
	command := exec.Command("/proc/self/exe", arguments...)
	command.Stdin = input

	// Background helpers must not keep the workspace mount busy during shutdown.
	command.Dir = "/"
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	command.ExtraFiles = []*os.File{writer}

	if device != nil {
		command.ExtraFiles = append(command.ExtraFiles, device)
	}

	if len(arguments) > 0 && arguments[0] == "--session-broker" {
		command.Stderr = os.Stderr
	}

	err = command.Start()
	if err != nil {
		return 0, err
	}

	writer.Close()

	timeout := 20 * time.Second

	if len(arguments) > 0 && arguments[0] == "--serve-desktop" {
		timeout = time.Minute
	}

	if len(arguments) > 0 && arguments[0] == "--serve-cache" && !slices.Contains(arguments, "--skip-cache-startup") {
		timeout = cache.StartupTimeout
	}

	reader.SetReadDeadline(time.Now().Add(timeout))

	message, err := bufio.NewReader(reader).ReadString('\n')
	if err == nil && message == "ready\n" {
		pid := command.Process.Pid
		return pid, command.Process.Release()
	}

	command.Process.Kill()
	command.Wait()

	if message != "" {
		return 0, fmt.Errorf("start guest helper: %s", strings.TrimSpace(message))
	}

	return 0, fmt.Errorf("start guest helper: %w", err)
}

func serveResize(controlPath, terminalPath string, ready *os.File) error {
	// The control helper must survive memory pressure in the interactive workload.
	err := os.WriteFile("/proc/self/oom_score_adj", []byte("-1000"), 0)
	if err != nil {
		return fmt.Errorf("protect guest control helper from OOM: %w", err)
	}

	control, err := os.OpenFile(controlPath, os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open resize channel: %w", err)
	}

	defer control.Close()

	err = configureSerial(int(control.Fd()))
	if err != nil {
		return fmt.Errorf("configure resize channel: %w", err)
	}

	terminal, err := os.OpenFile(terminalPath, os.O_WRONLY|unix.O_NOCTTY, 0)
	if err != nil {
		return fmt.Errorf("open guest terminal: %w", err)
	}

	defer terminal.Close()

	var reply [1]byte

	_, err = control.Write(reply[:])
	if err != nil {
		return err
	}

	_, err = io.WriteString(ready, "ready\n")
	ready.Close()

	if err != nil {
		return err
	}

	var frame [4]byte

	for {
		_, readErr := io.ReadFull(control, frame[:])

		if errors.Is(readErr, io.EOF) {
			return nil
		}

		if readErr != nil {
			return readErr
		}

		// Each frame is uint16 columns, uint16 rows, both little-endian.
		// Zero dimensions request shutdown through PID 1, independently of the console.
		size := unix.Winsize{
			Col: binary.LittleEndian.Uint16(frame[0:2]),
			Row: binary.LittleEndian.Uint16(frame[2:4]),
		}

		reply[0] = 1

		if size.Col == 0 && size.Row == 0 {
			err = requestGuestShutdown()
			if err == nil {
				reply[0] = 0
			}
		} else if size.Col != 0 && size.Row != 0 {
			err = unix.IoctlSetWinsize(int(terminal.Fd()), unix.TIOCSWINSZ, &size)
			if err == nil {
				reply[0] = 0
			}
		}

		_, err = control.Write(reply[:])
		if err != nil {
			return err
		}
	}
}

func requestGuestShutdown() error {
	// The marker only enables Alpine's accelerated clean shutdown. Failure to
	// create it must not prevent PID 1 from running its normal shutdown sequence.
	os.WriteFile("/run/initdc-poweroff", nil, 0600)

	init, err := os.Readlink("/proc/1/exe")
	if err != nil {
		return err
	}

	if init == "/bin/busybox" || init == "/usr/bin/busybox" {
		// BusyBox poweroff sends SIGUSR2 to init. Avoid forking under memory pressure.
		return unix.Kill(1, unix.SIGUSR2)
	}

	return exec.Command("poweroff").Run()
}

func configureSerial(descriptor int) error {
	settings, err := unix.IoctlGetTermios(descriptor, unix.TCGETS)
	if err != nil {
		return err
	}

	settings.Iflag = 0
	settings.Oflag = 0
	settings.Lflag = 0
	settings.Cflag = unix.B115200 | unix.CS8 | unix.CREAD | unix.CLOCAL
	settings.Ispeed = unix.B115200
	settings.Ospeed = unix.B115200
	settings.Cc[unix.VMIN] = 1
	settings.Cc[unix.VTIME] = 0

	return unix.IoctlSetTermios(descriptor, unix.TCSETS, settings)
}
