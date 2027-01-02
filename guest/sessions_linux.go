package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coalaura/contain/internal/guestgpu"
	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

const (
	sessionInitName        = "initdc"
	sessionStopGrace       = 2 * time.Second
	deviceDiscoveryTimeout = 10 * time.Second
	deviceDetachTimeout    = 10 * time.Second
)

type guestSession struct {
	command     *exec.Cmd
	writer      sessionwire.Writer
	done        chan struct{}
	ready       bool
	closing     bool
	queue       chan sessionwire.Frame
	control     chan sessionwire.Frame
	failure     error
	cleanupSafe bool
}

type guestBroker struct {
	desktop        desktopCache
	mutex          sync.Mutex
	sessions       map[string]*guestSession
	output         *sessionwire.Transport
	workspaceUsers [len(workspaceRoots)]int
}

func (broker *guestBroker) start(frame sessionwire.Frame) {
	broker.mutex.Lock()

	if broker.sessions[frame.ID] != nil || len(broker.sessions) >= sessionwire.MaxSessions {
		broker.mutex.Unlock()

		broker.output.Write(sessionwire.Frame{Kind: "cleaned", ID: frame.ID, Error: "guest session limit or duplicate ID"})

		return
	}

	child := &guestSession{done: make(chan struct{}), queue: make(chan sessionwire.Frame, 64), control: make(chan sessionwire.Frame, 1)}
	broker.sessions[frame.ID] = child

	broker.trackWorkspaceRoots(&frame, 1)

	broker.mutex.Unlock()

	go broker.run(child, frame)
}

func (broker *guestBroker) run(child *guestSession, frame sessionwire.Frame) {
	status := 1

	child.cleanupSafe = true

	sessionErr := prepareGuestTemporary(&frame.Tmp)
	if sessionErr == nil && frame.Desktop != nil {
		sessionErr = broker.desktop.ensure(*frame.Desktop)
	}

	if sessionErr == nil {
		sessionErr = broker.launch(child, frame, &status)
	}

	var cleanupErr error

	if child.cleanupSafe {
		if frame.Tmp.Backing == "guest" && frame.Tmp.Directory != "" {
			cleanupErr = os.RemoveAll(frame.Tmp.Directory)
		}

		cleanupErr = errors.Join(cleanupErr, detachSessionDevices(frame.Mounts))

		// A clean teardown lets the host release ports even if preparation failed.
		if sessionErr != nil {
			reportErr := broker.output.WriteWait(sessionwire.Frame{Kind: "error", ID: frame.ID, Error: sessionErr.Error()})
			if reportErr != nil {
				cleanupErr = errors.Join(cleanupErr, sessionErr, fmt.Errorf("report session failure: %w", reportErr))
			}
		}
	} else {
		cleanupErr = sessionErr
	}

	broker.mutex.Lock()
	delete(broker.sessions, frame.ID)
	close(child.done)

	if child.cleanupSafe {
		broker.trackWorkspaceRoots(&frame, -1)
	}

	broker.mutex.Unlock()

	message := sessionwire.Frame{Kind: "cleaned", ID: frame.ID, Status: status}

	if cleanupErr != nil {
		message.Error = cleanupErr.Error()
	}

	broker.output.Write(message)
}

// Hold broker.mutex across registration and cleanup: removing a shared
// mountpoint can detach mounts in another session's namespace.
func (broker *guestBroker) trackWorkspaceRoots(frame *sessionwire.Frame, delta int) {
	for index, root := range workspaceRoots {
		if !usesWorkspaceRoot(frame, root) {
			continue
		}

		broker.workspaceUsers[index] += delta
		if broker.workspaceUsers[index] == 0 {
			_ = unix.Rmdir(root)
		}
	}
}

func (broker *guestBroker) launch(child *guestSession, frame sessionwire.Frame, status *int) error {
	// Linux ties Pdeathsig to the thread that created the child.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	input, writer, err := os.Pipe()
	if err != nil {
		return err
	}

	defer input.Close()
	defer writer.Close()

	reader, output, err := os.Pipe()
	if err != nil {
		return err
	}

	defer reader.Close()
	defer output.Close()

	command := exec.Command("/proc/self/exe")
	command.Args[0] = sessionInitName
	command.Stdin = input
	command.Stdout = output
	command.Stderr = os.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS,
		Pdeathsig:  syscall.SIGKILL,
		Setsid:     true,
	}

	err = command.Start()
	if err != nil {
		return err
	}

	child.cleanupSafe = false

	input.Close()
	output.Close()

	// Make setup cancellable before init can read the launch request.
	broker.mutex.Lock()
	child.command = command
	closing := child.closing
	broker.mutex.Unlock()

	if closing {
		command.Process.Kill()
	} else {
		child.writer.Output = guestDeadlineWriter{file: writer}

		err = child.writer.Write(frame)
		if err != nil {
			command.Process.Kill()
		} else {
			go broker.forwardInput(child)
		}
	}

	var (
		finished    bool
		deliveryErr error
	)

	for err == nil {
		var event sessionwire.Frame

		event, err = sessionwire.Read(reader)
		if err != nil {
			break
		}

		event.ID = frame.ID

		if event.Kind == "ready" {
			broker.mutex.Lock()
			child.ready = true
			broker.mutex.Unlock()
		}

		if event.Kind == "finished" {
			*status = event.Status

			finished = true

			continue
		}

		if event.Kind == "error" {
			deliveryErr = errors.Join(deliveryErr, errors.New(event.Error))

			continue
		}

		writeErr := broker.output.WriteWait(event)
		if writeErr != nil {
			deliveryErr = errors.Join(deliveryErr, fmt.Errorf("deliver session output: %w", writeErr))

			command.Process.Kill()

			*status = 1

			break
		}
	}

	waited := make(chan error, 1)

	go func() {
		waited <- command.Wait()
	}()

	select {
	case waitErr := <-waited:
		if command.ProcessState == nil {
			return errors.Join(deliveryErr, errors.New("session namespace exit could not be confirmed"), waitErr)
		}

		// Exiting PID 1 kills and reaps all remaining processes in its namespace.
		child.cleanupSafe = true

		broker.mutex.Lock()
		closing = child.closing
		inputErr := child.failure
		broker.mutex.Unlock()

		if err != nil && !errors.Is(err, io.EOF) && (!closing || !errors.Is(err, unix.EPIPE)) {
			deliveryErr = errors.Join(deliveryErr, fmt.Errorf("read session output: %w", err))
		}

		if !finished {
			deliveryErr = errors.Join(deliveryErr, inputErr)

			if !closing && deliveryErr == nil {
				deliveryErr = errors.Join(deliveryErr, errors.New("guest session ended without completion status"))
			}
		}

		if !closing {
			deliveryErr = errors.Join(deliveryErr, waitErr)
		}

		return deliveryErr
	case <-time.After(15 * time.Second):
		command.Process.Kill()

		return errors.New("session namespace exit could not be confirmed")
	}
}

func (broker *guestBroker) deliver(frame sessionwire.Frame) {
	broker.mutex.Lock()
	defer broker.mutex.Unlock()

	child := broker.sessions[frame.ID]
	if child == nil || child.closing {
		return
	}

	if frame.Kind == "close" {
		child.closing = true
		if child.command == nil {
			return
		}

		process := child.command.Process

		if !child.ready {
			// Init does not read control frames until the workload is running.
			process.Kill()

			return
		}

		// Bound shutdown even if init's input pipe is full.
		time.AfterFunc(sessionStopGrace, func() {
			process.Kill()
		})
	}

	queue := child.queue

	if frame.Kind == "resize" || frame.Kind == "close" {
		queue = child.control

		select {
		case <-queue:
		default:
		}
	}

	select {
	case queue <- frame:
	default:
		child.failure = errors.New("guest session input queue exhausted")
		child.closing = true

		if child.command != nil {
			child.command.Process.Kill()
		}
	}
}

func (broker *guestBroker) forwardInput(child *guestSession) {
	for {
		var frame sessionwire.Frame

		select {
		case <-child.done:
			return
		case frame = <-child.control:
		default:
			select {
			case <-child.done:
				return
			case frame = <-child.control:
			case frame = <-child.queue:
			}
		}

		err := child.writer.Write(frame)
		if err != nil {
			broker.mutex.Lock()
			child.failure = fmt.Errorf("forward guest stdin: %w", err)
			broker.mutex.Unlock()

			child.command.Process.Kill()

			return
		}

		if frame.Kind == "close" {
			return
		}
	}
}

func runSessionHelper(arguments []string) error {
	switch arguments[0] {
	case "--session-broker":
		if len(arguments) == 1 {
			return serveSessionBroker(0)
		}

		firstBus, err := strconv.ParseUint(arguments[1], 10, 8)
		if err != nil {
			return err
		}

		return serveSessionBroker(int(firstBus))
	case "--session-exec":
		return sessionExec(arguments[1:])
	case "--session-detach":
		if len(arguments) < 2 {
			return errors.New("missing device tag")
		}

		if len(arguments) == 2 {
			return removeGuestPCI(arguments[1], 0)
		}

		bus, err := strconv.ParseUint(arguments[2], 10, 8)
		if err != nil {
			return err
		}

		return removeGuestPCI(arguments[1], int(bus))
	default:
		return errors.New("unknown session helper mode")
	}
}

func serveSessionBroker(firstBus int) error {
	err := prepareRuntimes()
	if err != nil {
		return fmt.Errorf("prepare runtime cache: %w", err)
	}

	cleanWorkspaceRoots()

	directories := [...]string{"/root/.config", "/root/.local"}

	for _, directory := range directories {
		err := os.MkdirAll(directory, 0755)
		if err != nil {
			return err
		}
	}

	err = cleanGuestTemporary()
	if err != nil {
		return err
	}

	control, err := connectGuestVSOCK(sessionwire.BrokerPort, false)
	if err != nil {
		return err
	}

	defer control.Close()

	manual := claimSessionBuses(firstBus)

	ready := os.NewFile(3, "ready")
	fmt.Fprintln(ready, "ready")
	ready.Close()

	broker := guestBroker{sessions: make(map[string]*guestSession, sessionwire.MaxSessions)}

	broker.output = sessionwire.NewTransport(guestDeadlineWriter{file: control}, func(error) {
		control.Close()
	})

	defer broker.output.Close(errors.New("guest session transport closed"))

	defer func() {
		broker.mutex.Lock()
		defer broker.mutex.Unlock()

		for _, child := range broker.sessions {
			child.closing = true
			if child.command != nil {
				child.command.Process.Kill()
			}
		}
	}()

	reader := bufio.NewReader(control)

	for {
		frame, readErr := sessionwire.Read(reader)
		if readErr != nil {
			return readErr
		}

		err = broker.output.Receive(frame)
		if err != nil {
			return err
		}

		for index := range frame.Mounts {
			share := &frame.Mounts[index]
			if share.PCIBus < 0 || share.PCIBus >= len(manual) || !manual[share.PCIBus] {
				share.PCIBus = 0
			}
		}

		switch frame.Kind {
		case "ack":
		case "open":
			broker.start(frame)
		case "discard":
			go func() {
				detachErr := detachSessionDevices(frame.Mounts)
				response := sessionwire.Frame{Kind: "cleaned", ID: frame.ID}

				if detachErr != nil {
					response.Error = detachErr.Error()
				}

				broker.output.Write(response)
			}()
		case "gui":
			if frame.Desktop != nil {
				go func() {
					err := broker.desktop.ensure(*frame.Desktop)
					if err != nil {
						broker.output.WriteWait(desktopFailure(frame, fmt.Errorf("prepare desktop cache: %w", err)))

						return
					}

					broker.deliver(frame)
				}()
			}
		case "input", "eof", "resize", "close":
			broker.deliver(frame)
		default:
			return fmt.Errorf("invalid shared session frame kind %q", frame.Kind)
		}
	}
}

// Each session has a private init process. Set the environment here so both
// the console and desktop children (including later attachments) inherit it.
func configureSessionGPU() error {
	for _, setting := range guestgpu.Settings() {
		key, value, _ := strings.Cut(setting, "=")

		err := os.Setenv(key, value)
		if err != nil {
			return err
		}
	}

	loader := "/run/gpu/loader"

	previous := os.Getenv("LD_LIBRARY_PATH")
	if previous != "" {
		loader += ":" + previous
	}

	err := os.Setenv("LD_LIBRARY_PATH", loader)
	if err != nil {
		return err
	}

	return os.Setenv("PATH", "/run/gpu/bin:"+os.Getenv("PATH"))
}

func sessionInit() (result error) {
	// Session cleanup signals every other process in the PID namespace.
	if os.Getpid() != 1 {
		return errors.New("session init requires PID 1")
	}

	// Ordinary session processes must not reopen the privileged init's control
	// pipes or descriptors through /proc, even when running as guest root.
	err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		return err
	}

	// Try to name the process leader even if Go scheduled us on another thread.
	_ = os.WriteFile("/proc/self/comm", []byte(sessionInitName), 0)

	request, err := sessionwire.Read(os.Stdin)
	if err != nil {
		return err
	}

	// Exec inherits a blocking stdout descriptor. Reopen it for pollable, bounded writes.
	transport, err := os.OpenFile("/proc/self/fd/1", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}

	defer transport.Close()

	output := &sessionwire.Writer{Output: guestDeadlineWriter{file: transport}}

	defer func() {
		if result != nil {
			output.Write(sessionwire.Frame{Kind: "error", Error: result.Error()})
		}
	}()

	// unshare(CLONE_NEWNET) is thread-local. Keep the network relay and shell
	// launches on this thread and retire it when session init exits.
	runtime.LockOSThread()

	var desktop *os.File

	if request.Desktop != nil {
		desktop, err = dialDesktop(*request.Desktop)
		if err != nil {
			return err
		}

		defer desktop.Close()
	}

	relays := make(map[int]string, len(request.Mounts)+1)

	err = setupSessionMounts(&request, relays)
	if err != nil {
		return err
	}

	if request.GPU {
		err = configureSessionGPU()
		if err != nil {
			return fmt.Errorf("configure session Vulkan: %w", err)
		}
	}

	command := exec.Command("/proc/self/exe", "--session-exec", request.Command)

	streams, err := openSessionIO(command, request.Interactive)
	if err != nil {
		return err
	}

	defer streams.close()

	command.Dir = request.Directory
	command.Env = append(request.Terminal.Environment(os.Environ()), "XDG_RUNTIME_DIR=/run/user/0")

	if desktop != nil {
		_, err = launchGuestService(nil, desktop, "--serve-desktop", request.Directory)
		desktop.Close()

		if err != nil {
			return err
		}

		command.Env = desktopEnvironment(command.Env)
	}

	ready := sessionwire.Frame{Kind: "ready"}

	if request.CheckDisk {
		ready.DiskPercent = guestDiskPercent()
	}

	err = command.Start()

	if request.Interactive {
		// Closing the PTY master hangs up init. Wait until after Start so
		// the workload keeps its usual SIGHUP disposition.
		signal.Ignore(syscall.SIGHUP)
	}

	if err != nil {
		return err
	}

	pid := command.Process.Pid
	command.Process.Release()
	streams.closeChild()

	err = output.Write(ready)
	if err != nil {
		return err
	}

	readDone := make(chan error, 2)
	inputStopped := make(chan error, 1)
	readers := 1

	go forwardGuestOutput(streams.stdout, "output", request.Interactive, output, readDone)

	if !request.Interactive {
		readers++
		go forwardGuestOutput(streams.stderr, "stderr", false, output, readDone)
	}

	go streams.receive(pid, &request, inputStopped, unix.Gettid(), output)

	var relayErr error

	status := 1
	exited := false

	for {
		var waited unix.WaitStatus

		child, waitErr := unix.Wait4(-1, &waited, 0, nil)
		if errors.Is(waitErr, unix.EINTR) {
			continue
		}

		if errors.Is(waitErr, unix.ECHILD) {
			break
		}

		if waitErr != nil {
			return waitErr
		}

		if child == pid {
			exited = true
			status = waited.ExitStatus()

			if waited.Signaled() {
				status = 128 + int(waited.Signal())
			}
		}

		if relays == nil {
			continue
		}

		if name, relay := relays[child]; relay {
			if waited.Signaled() {
				relayErr = fmt.Errorf("%s terminated unexpectedly: %s", name, waited.Signal())
			} else {
				relayErr = fmt.Errorf("%s exited unexpectedly with status %d", name, waited.ExitStatus())
			}
		} else if !exited || streams.stopping(pid) {
			// Reap adopted jobs until the signaled groups are gone. The broker
			// enforces the original deadline independently of the relays.
			continue
		}

		// Once teardown starts, the remaining relay exits are expected.
		relays = nil
		unix.Kill(-1, unix.SIGKILL)
	}

	drain := time.NewTimer(5 * time.Second)
	defer drain.Stop()

	for range readers {
		select {
		case outputErr := <-readDone:
			result = errors.Join(result, outputErr)
		case <-drain.C:
			return errors.Join(result, errors.New("session output drain timed out"))
		}
	}

	select {
	case inputErr := <-inputStopped:
		result = errors.Join(result, inputErr)
	default:
		// Input cancellation and output errors also kill the namespace's children.
		if result == nil {
			result = relayErr
		}
	}

	if result != nil {
		return result
	}

	// All file handles are closed before unmounting. Namespace destruction is the
	// final cleanup barrier even if a command altered its own mount topology.
	for _, v := range slices.Backward(request.Mounts) {
		if v.FuseToken != "" {
			// The relay exited with the other children. Namespace teardown
			// drops even nested mounts whose disconnected parents cannot be walked.
			continue
		}

		err = unix.Unmount(v.Path, 0)
		if err != nil {
			return err
		}
	}

	return output.Write(sessionwire.Frame{Kind: "finished", Status: status})
}

func sessionExec(arguments []string) error {
	// Capability bounding sets are thread-local; exec must use this same thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	err := restrictWorkload()
	if err != nil {
		return err
	}

	return execShell(arguments)
}

func restrictWorkload() error {
	// Keep ordinary file ownership, ptrace and networking operations, but prevent
	// access to VM-wide mounts, devices, clocks, modules and power controls.
	capabilities := []int{unix.CAP_SYS_ADMIN, unix.CAP_SYS_BOOT, unix.CAP_SYS_MODULE, unix.CAP_SYS_RAWIO, unix.CAP_SYS_TIME, unix.CAP_MKNOD, unix.CAP_NET_ADMIN, unix.CAP_SYS_PTRACE, unix.CAP_SYS_RESOURCE}

	for _, capability := range capabilities {
		err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(capability), 0, 0, 0)
		if err != nil {
			return err
		}
	}

	return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
}

func execShell(arguments []string) error {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/bash"

		err := os.Setenv("SHELL", shell)
		if err != nil {
			return err
		}
	}

	argv := []string{shell, "-l"}

	if len(arguments) > 0 && arguments[0] != "" {
		argv = []string{shell, "-lc", arguments[0]}
	}

	return syscall.Exec(shell, argv, os.Environ())
}

func sessionPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/pts/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}

	err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0)
	if err != nil {
		master.Close()

		return nil, nil, err
	}

	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()

		return nil, nil, err
	}

	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()

		return nil, nil, err
	}

	return master, slave, nil
}

func detachSessionDevices(mounts []sessionwire.Mount) error {
	// All devices must detach within the host's single session cleanup window.
	ctx, cancel := context.WithTimeout(context.Background(), deviceDetachTimeout)
	defer cancel()

	for index := range mounts {
		if mounts[index].FuseToken != "" {
			continue
		}

		command := exec.CommandContext(ctx, "/proc/self/exe", "--session-detach", mounts[index].Tag, strconv.Itoa(mounts[index].PCIBus))
		command.Stderr = os.Stderr

		err := command.Start()
		if err != nil {
			return err
		}

		done := make(chan error, 1)

		go func() {
			done <- command.Wait()
		}()

		select {
		case err = <-done:
		case <-ctx.Done():
			err = ctx.Err()
		}

		if err != nil {
			return fmt.Errorf("detach %s: %w", mounts[index].Tag, err)
		}
	}

	return nil
}

func removeGuestPCI(tag string, bus int) error {
	var (
		device string
		err    error
	)

	rescanErr := waitForVirtioFS(bus, func() bool {
		device, err = findGuestPCI(tag)
		return device != "" || err != nil
	})

	if rescanErr != nil {
		return fmt.Errorf("discover VirtIO-FS tag %q: %w", tag, rescanErr)
	}

	if err != nil {
		return fmt.Errorf("resolve guest VirtIO-FS device for tag %q: %w", tag, err)
	}

	if device == "" {
		return fmt.Errorf("timed out discovering VirtIO-FS tag %q after %s: use a guest kernel that exposes tag and device entries under /sys/fs/virtiofs", tag, deviceDiscoveryTimeout)
	}

	err = os.WriteFile(filepath.Join(filepath.Dir(device), "remove"), []byte("1\n"), 0200)
	if err != nil {
		return fmt.Errorf("detach VirtIO-FS tag %q: guest requires writable PCI removal via sysfs: %w", tag, err)
	}

	return nil
}

func findGuestPCI(tag string) (string, error) {
	devices, err := filepath.Glob("/sys/fs/virtiofs/*/tag")
	if err != nil {
		return "", err
	}

	for _, device := range devices {
		data, readErr := os.ReadFile(device)
		if readErr != nil || strings.TrimSpace(string(data)) != tag {
			continue
		}

		// The tag can appear before the device symlink during hotplug.
		path, err := filepath.EvalSymlinks(filepath.Join(filepath.Dir(device), "device"))
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return path, err
	}

	return "", nil
}
