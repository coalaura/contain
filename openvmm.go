package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	imagecreate "github.com/coalaura/contain/internal/create"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	embedded "github.com/coalaura/contain/internal/openvmm"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
	"github.com/coalaura/contain/internal/terminal"
	"github.com/coalaura/contain/internal/vmrpc"
)

func (owner *imageSupervisor) runVM(ctx context.Context, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string, temporary bool) (*sessionlog.Writer, error) {
	if channelClosed(session.requested) {
		return nil, nil
	}

	skipCacheStartup, err := cleanStartup(ctx, temporary)
	if err != nil {
		return nil, err
	}

	sessionID := owner.vm.ID

	output, err := sessionlog.New(paths.LogsDirectory, "contain-"+sessionID+".log", config.Logs.MaxBytes())
	if err != nil {
		return nil, fmt.Errorf("create session log: %w", err)
	}

	log.Subf("Session log: %s\n", output.Name())

	networkOutput, err := sessionlog.New(paths.LogsDirectory, "contain-network-"+sessionID+".log", config.Logs.MaxBytes())
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create network log: %w", err), output.Close())
	}

	log.Subf("Network log: %s\n", networkOutput.Name())

	healthOutput, err := sessionlog.New(paths.LogsDirectory, "contain-health-"+sessionID+".log", config.Logs.MaxBytes())
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create health log: %w", err), output.Close(), networkOutput.Close())
	}

	log.Subf("Health log: %s\n", healthOutput.Name())

	logger := slog.New(slog.NewJSONHandler(healthOutput, nil))

	session.events.setOutput(healthOutput)

	logger.Info("session_start", "processors", config.Machine.Processors, "memory_gib", config.Machine.Memory)

	err = runOpenVMM(ctx, sessionID, output, networkOutput, logger, mounts, snapshots, command, temporary, skipCacheStartup)

	if errors.Is(err, errFuseShutdown) {
		// The OS releases locks when the supervisor exits, even if a worker is
		// stuck in the kernel. Leave a fail-closed marker in the existing lock.
		_, markErr := owner.imageLock.WriteString("FUSE worker shutdown could not be confirmed. Verify all FUSE workers have exited before clearing this file.\n")
		err = errors.Join(err, markErr, owner.imageLock.Sync())
	}

	if err != nil {
		fmt.Fprintln(output, err)
	}

	logger.Info("session_end", "error", err)

	session.events.setOutput(nil)

	// Gateway admission is sealed. Sessions admitted during boot can still
	// log a disconnect even if the guest broker never started.
	owner.mutex.Lock()
	pending := len(owner.sessions) != 0 && (channelClosed(owner.hotplug) || channelClosed(owner.boot))
	owner.mutex.Unlock()

	if pending {
		return networkOutput, errors.Join(err, output.Close(), healthOutput.Close())
	}

	return nil, errors.Join(err, output.Close(), networkOutput.Close(), healthOutput.Close())
}

func runOpenVMM(ctx context.Context, sessionID string, output, networkOutput io.Writer, logger *slog.Logger, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string, temporary, skipCacheStartup bool) (result error) {
	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	logStartupStep(timer, "Preparing VM...")

	startupCtx, stopStartup := session.startupContext(ctx)
	defer stopStartup()

	// A graceful stop cancels optional startup work. Before launch only
	// cancellation of the supervisor itself is a failure.
	if startupCtx.Err() != nil {
		return ctx.Err()
	}

	// Overlap boot image preparation with host setup. Join before releasing
	// the image lock, including on early return from host preparation.
	var (
		inspect sync.WaitGroup
		boot    machineBoot
		bootErr error
	)

	inspect.Go(func() {
		boot, bootErr = guestBoot(&config.Machine)
		if bootErr == nil {
			boot.initrd, bootErr = imagecreate.GuestInitramfs(config.Machine.Directory, config.Machine.Initrd, guestAgentBinary)
		}
	})

	defer func() {
		inspect.Wait()

		if boot.initrd != "" {
			result = errors.Join(result, os.Remove(boot.initrd))
		}
	}()

	temporaryStorage, err := prepareHostTemporary()
	if err != nil {
		return err
	}

	defer func() {
		if !errors.Is(result, errFuseShutdown) {
			result = errors.Join(result, temporaryStorage.close())
		}
	}()

	temporaryDirectory := ""

	if imageOwner != nil {
		imageOwner.temporary = temporaryStorage
	} else if config.Machine.Tmp.Backing == "host" {
		temporaryDirectory, err = temporaryStorage.create()
		if err != nil {
			return err
		}
	}

	err = mount.Validate(mounts)
	if err != nil {
		return err
	}

	err = validateNetworkShares(mounts, snapshots)
	if err != nil {
		return err
	}

	var (
		authority *network.Authority
		publicCA  []byte
	)

	if config.Machine.Network.Mode != "closed" {
		authority, err = network.LoadAuthority(config.Machine.Directory)
		if err != nil {
			return fmt.Errorf("load network CA: %w", err)
		}

		publicCA = authority.PublicCertificate()
	}

	var credentials *network.Credentials

	if imageOwner != nil {
		credentials = imageOwner.credentials
	} else {
		credentials, err = config.Machine.Network.LoadCredentials(paths.DataDirectory, mounts)
		if err != nil {
			return err
		}
	}

	if startupCtx.Err() != nil {
		return ctx.Err()
	}

	logStartupStep(timer, "Preparing VSOCK...")

	service, err := network.NewService(config.Machine.Network, config.Machine.DNS, authority, credentials, networkOutput)
	if err != nil {
		return err
	}

	defer func() {
		if !errors.Is(result, errFuseShutdown) {
			result = errors.Join(result, service.Close())
		}
	}()

	sockets, err := newVMSockets(&config.Machine, service, temporary)
	if err != nil {
		return err
	}

	exports := mounts

	if temporaryDirectory != "" {
		exports = append(exports, temporaryMount(temporaryDirectory))
	}

	var (
		guestMounts      []sessionwire.Mount
		fuseDisconnected chan string
	)

	if sockets.fuse != "" {
		if imageOwner == nil {
			fuseDisconnected = make(chan string, 1)
		}

		server, listenErr := startFuseServer(sockets.fuse, fuseDisconnected)
		if listenErr != nil {
			return fmt.Errorf("start FUSE relay: %w", listenErr)
		}

		defer func() {
			result = errors.Join(result, server.close())
		}()

		if imageOwner != nil {
			imageOwner.fuse = server
		} else {
			guestMounts, err = server.attach(exports)
			if err != nil {
				return err
			}
		}
	} else if imageOwner == nil {
		guestMounts = guestShares(exports)
	}

	logStartupStep(timer, "Preparing guest environment...")

	var guestAuth guestCredentials

	// Shared images can receive regular joins even when started with --plain.
	if config.Machine.Network.InspectHTTPS() && (!session.plain || imageOwner != nil) {
		guestAuth, err = prepareGuestCredentials(credentials.Accounts)
		if err != nil {
			return fmt.Errorf("prepare guest credentials: %w", err)
		}
	}

	files, err := prepareGuestHelper(publicCA, guestAuth, guestMounts)
	if err != nil {
		return err
	}

	if startupCtx.Err() != nil {
		return ctx.Err()
	}

	inspect.Wait()

	if bootErr != nil {
		return bootErr
	}

	boot.systemUUID, err = image.SystemUUID(config.Machine.Disk)
	if err != nil {
		return fmt.Errorf("load system UUID: %w", err)
	}

	var gateway *network.Gateway

	if imageOwner != nil {
		imageOwner.network = service
	} else {
		gateway, err = service.StartTemporary(ctx, sessionID)
		if err != nil {
			return err
		}
	}

	processCtx, stopProcess := context.WithCancel(ctx)
	defer stopProcess()

	consoleCtx, stopConsole := context.WithCancel(ctx)
	defer stopConsole()

	start := time.Now()

	if startupCtx.Err() != nil {
		return ctx.Err()
	}

	processExited := session.processExited

	logStartupStep(timer, "Starting VM...")

	exited := make(chan struct{})

	var (
		processErr error
		networkErr error
	)

	go func() {
		processErr = embedded.RunRPC(processCtx, sockets.rpc, output)
		close(processExited)

		// VM exit can precede every session handler. Seal admission and drain
		// the gateways before announcing completion or releasing shared resources.
		networkErr = service.Shutdown()

		exitCode := 0

		failure, failed := errors.AsType[*embedded.ExitError](processErr)
		if failed {
			exitCode = failure.Code
		} else if processErr != nil {
			exitCode = -1
		}

		logger.Info("vm_exited", "pid", os.Getpid(), "exit_code", exitCode, "exit_code_hex", fmt.Sprintf("0x%08x", uint32(exitCode)), "elapsed_seconds", time.Since(start).Seconds(), "cancellation_requested", processCtx.Err() != nil, "error", processErr)

		close(exited)
		stopConsole()
	}()

	defer func() {
		if processCtx.Err() == nil {
			select {
			case <-exited:
			default:
				logger.Info("vm_stop_requested", "reason", "session_cleanup")
			}
		}

		stopProcess()
		<-exited

		gateway.LogSessionEnd(channelClosed(session.commandExited) || channelClosed(session.requested))

		if result == nil && processErr != nil && !errors.Is(processErr, context.Canceled) {
			result = processErr
		}

		// Run only returns once native VM execution has stopped. A gateway
		// timeout is reportable but does not retain the image or its shares.
		result = errors.Join(result, networkErr)

		warnDiskUsage(output)
	}()

	log.Subln("Connecting to OpenVMM...")

	connection, err := connectVMRPC(startupCtx, sockets.rpc, processExited)
	if err != nil {
		return startupResult(ctx, startupCtx, startupError(ctx, processExited, &processErr, err))
	}

	client := vmrpc.New(connection)
	defer client.Close()

	if imageOwner != nil {
		imageOwner.rpc = client
	}

	layout := resolveMachine(&config.Machine, boot, sockets, exports, temporary)
	configuration, firstBus := vmConfig(&layout)

	if imageOwner != nil {
		imageOwner.firstBus = firstBus
	}

	device := "ttyS0"

	if boot.legacyConsole {
		device = "hvc0"
	}

	connectStart := time.Now()

	stage := "console_listen_failed"

	conn, err := openBootConsole(startupCtx, sockets.console, func() error {
		stage = "vm_create_failed"

		err := client.CallContext(startupCtx, "CreateVM", vmrpc.Bytes(1, configuration))
		if err != nil {
			return err
		}

		stage = "console_accept_failed"

		return nil
	})

	if err != nil {
		logger.Error(stage, "device", device, "elapsed_ms", time.Since(connectStart).Milliseconds(), "error", err)

		return startupResult(ctx, startupCtx, err)
	}

	con := newConsole(conn, output)
	defer con.Close()

	logger.Info("console_connected", "device", device, "elapsed_ms", time.Since(connectStart).Milliseconds())

	// Validated joins can now use the removable ports. Don't hold up ResumeVM
	// waiting for a frontend: later joins can still hotplug during guest boot.
	if imageOwner != nil && imageOwner.fuse == nil {
		close(imageOwner.hotplug)
	}

	resumeStart := time.Now()

	err = client.CallContext(startupCtx, "ResumeVM", nil)
	if err != nil {
		logger.Error("vm_resume_failed", "elapsed_ms", time.Since(resumeStart).Milliseconds(), "error", err)

		return startupResult(ctx, startupCtx, err)
	}

	logger.Info("vm_started", "pid", os.Getpid(), "embedded", true)

	// Temporary guests write only to their overlay, so the locked base image
	// can be inspected during boot. Join the reader before releasing the disk.
	var inspection sync.WaitGroup

	if temporary && config.Machine.Cache.Enabled {
		inspectCtx, cancel := context.WithCancel(startupCtx)
		defer inspection.Wait()
		defer cancel()

		inspection.Go(func() {
			skipCacheStartup = inspectTemporaryCaches(inspectCtx)
		})
	}

	logStartupStep(timer, "Waiting for guest login prompt...")

	err = loginGuest(consoleCtx, con, config.Machine.Login, timer, logger, resumeStart)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	// Until the control channel is ready, only the authenticated shell can
	// unmount the writable root cleanly if setup fails.
	controlReady := false

	defer func() {
		if !controlReady && !temporary && !channelClosed(processExited) && processCtx.Err() == nil {
			result = errors.Join(result, con.poweroffAfterBootstrapFailure(processCtx, processExited))
		}
	}()

	logStartupStep(timer, "Preparing guest helpers and control...")

	bootstrap, err := listenGuest(sockets.bootstrap)
	if err != nil {
		return fmt.Errorf("listen for guest bootstrap: %w", err)
	}

	defer bootstrap.Close()

	// Connect before bootstrap so the agent's UART readiness byte cannot be lost.
	resize, err := ConnectConsole(consoleCtx, sockets.resize, io.Discard)
	if err != nil {
		return startupError(ctx, exited, &processErr, fmt.Errorf("connect terminal resize channel: %w", err))
	}

	err = transferGuestData(consoleCtx, bootstrap, files, nil, func() error {
		return con.bootstrapGuest(consoleCtx)
	})

	if err != nil {
		resize.Close()

		return startupError(ctx, exited, &processErr, fmt.Errorf("prepare guest helpers and shutdown: %w", err))
	}

	control, err := terminal.StartResize(consoleCtx, resize.conn, -1)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	defer control.Close()

	session.setControl(control)

	controlReady = true
	startupComplete := false

	defer func() {
		if startupComplete {
			return
		}

		if channelClosed(session.requested) {
			result = startupResult(ctx, startupCtx, result)
			result = errors.Join(result, relayTerminal(ctx, con, exited, session.stdout))
		} else {
			// A failed bootstrap can leave a writable disk and active devices.
			// Use the guest shutdown channel while it is still available.
			session.requestShutdown()
		}

		// A guest may close its console before poweroff finishes. The original
		// shutdown deadline still owns escalation, not startup's cleanup defer.
		<-exited

		result = errors.Join(result, processErr)
	}()

	if channelClosed(session.requested) {
		return nil
	}

	if temporary {
		err = initializeGuestMounts(startupCtx, con, mounts)
		if err != nil {
			return err
		}

		if channelClosed(session.requested) {
			return nil
		}
	}

	if len(snapshots) > 0 {
		logStartupStep(timer, "Copying snapshots into guest...")

		err = transferGuestData(startupCtx, bootstrap, nil, snapshots, func() error {
			return copyGuestSnapshots(startupCtx, con, snapshots)
		})

		if err != nil {
			return startupError(ctx, exited, &processErr, err)
		}
	}

	bootstrap.Close()

	if channelClosed(session.requested) {
		return nil
	}

	if config.Machine.GPU {
		logStartupStep(timer, "Preparing guest Vulkan...")

		err = con.prepareGPU(startupCtx)
		if err != nil {
			return fmt.Errorf("prepare guest Vulkan: %w", err)
		}
	}

	logStartupStep(timer, "Configuring guest network...")

	err = initializeGuestNetwork(startupCtx, con, guestAuth)
	if err != nil {
		return err
	}

	if channelClosed(session.requested) {
		return nil
	}

	logStartupStep(timer, "Starting guest services...")

	inspection.Wait()

	var sessions *net.UnixListener

	if imageOwner != nil {
		sessions, err = listenGuest(sockets.sessions)
		if err != nil {
			return fmt.Errorf("listen for guest session broker: %w", err)
		}

		defer sessions.Close()
	}

	stopHealth, err := startGuestServices(startupCtx, con, sockets.health, logger, skipCacheStartup)
	if err != nil {
		return err
	}

	defer stopHealth()

	if gateway != nil {
		err = gateway.WaitReady(startupCtx)
		if err != nil {
			return err
		}
	}

	// A fast command may power off before its readiness marker is read. Keep
	// draining buffered console output even after the OpenVMM process exits.
	if channelClosed(session.requested) {
		return nil
	}

	if imageOwner != nil {
		broker, err := acceptGuest(startupCtx, sessions)
		if err != nil {
			return fmt.Errorf("accept guest session broker: %w", err)
		}

		sessions.Close()
		defer broker.Close()

		// Startup cleanup no longer needs the boot console.
		go io.Copy(io.Discard, con.Reader())

		startupComplete = true
		timer.Done()

		return runSharedGuest(consoleCtx, broker, exited, &processErr)
	}

	err = con.setupSessionTerminal(startupCtx, session.terminal, output)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	if session.gui {
		var slot desktopSlot

		link, desktopErr := slot.start(service, processExited)
		if desktopErr != nil {
			return desktopErr
		}

		defer link.cancel()

		start := guestAgentCommand + " --desktop-temporary " + strconv.FormatUint(uint64(link.endpoint.Port), 10) + " " + shellQuote(link.endpoint.Token)

		// Temporary VMs run the command in the boot shell.
		environment := `export DISPLAY=:0 FONTCONFIG_FILE="${FONTCONFIG_FILE:-/run/d/fonts.conf}"` +
			` XDG_DATA_DIRS="/run/d/share:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}"` +
			` XDG_CONFIG_DIRS="/run/d/xdg:${XDG_CONFIG_DIRS:-/etc/xdg}"`

		_, err = con.runShellOutputTimeout(startupCtx, start+" && "+environment, time.Minute)
		if err != nil {
			return startupError(ctx, exited, &processErr, err)
		}

		select {
		case err = <-link.ready:
			if err != nil {
				return err
			}
		case <-startupCtx.Done():
			return startupCtx.Err()
		case <-processExited:
			return errors.New("VM stopped during desktop startup")
		}
	}

	err = con.startCommand(startupCtx, command)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	startupComplete = true
	status := newGuestStatusWriter(session.stdout, con.exitMarker, session.commandExited)
	watchGuest := make(chan struct{})
	shutdownRequested := session.requested

	var guestErr error

	go func() {
		defer close(watchGuest)

		guestErr = waitGuestShutdown(processCtx, gateway.Done(), fuseDisconnected, status.exited, processExited, shutdownRequested, logger)
		if guestErr != nil {
			logger.Warn("guest_watch_ended", "error", guestErr)

			stopConsole()
			stopProcess()
		}
	}()

	defer func() {
		stopProcess()
		<-watchGuest
	}()

	took := time.Since(start).Round(time.Millisecond)

	log.Successf("Guest ready in %s.\n", took)

	logger.Info("guest_ready", "elapsed_seconds", time.Since(start).Seconds())

	session.started.Store(true)
	session.ready.Write([]byte{1})
	session.ready.Close()

	relayErr := relayTerminal(ctx, con, processExited, status)
	relayErr = errors.Join(relayErr, status.Flush())

	logger.Info("console_relay_ended", "error", relayErr, "command_status", status.status, "shutdown_requested", channelClosed(shutdownRequested), "vm_exited", channelClosed(processExited), "cleanup_complete", channelClosed(exited), "context_error", ctx.Err())

	con.Close()

	err = waitConsoleShutdown(ctx, processExited, exited, shutdownRequested, status.exited, shutdownGrace)
	if err != nil {
		return errors.Join(relayErr, err)
	}

	<-watchGuest

	// The watcher cancels OpenVMM to end a disconnected session. Reporting
	// that cancellation would hide the original failure in the frontend.
	if guestErr != nil && ctx.Err() == nil && errors.Is(processErr, context.Canceled) {
		processErr = nil
	}

	select {
	case <-shutdownRequested:
		// An explicit poweroff can terminate the command before its EXIT trap runs.
		// Preserve the shutdown failure rather than reporting its forced cancellation.
		if ctx.Err() == nil && errors.Is(guestErr, context.Canceled) {
			guestErr = nil
		}

		return errors.Join(relayErr, guestErr, processErr)
	default:
		return guestSessionResult(status.status, relayErr, guestErr, processErr)
	}
}

func connectVMRPC(ctx context.Context, address string, exited <-chan struct{}) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	dialer := net.Dialer{Timeout: time.Second}

	for {
		connection, err := dialer.DialContext(ctx, "unix", address)
		if err == nil {
			return connection, nil
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("OpenVMM RPC service unavailable: %w (last dial: %v)", ctx.Err(), err)
		case <-exited:
			return nil, err
		case <-time.After(time.Millisecond):
		}
	}
}

func waitConsoleShutdown(ctx context.Context, processExited, cleaned, requested, commandExited <-chan struct{}, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()

	// Once either shutdown signal fires, the host controller owns the deadline.
	select {
	case <-processExited:
	case <-cleaned:
	case <-requested:
	case <-commandExited:
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		if !channelClosed(processExited) && !channelClosed(cleaned) {
			return errors.New("guest console disconnected without VM shutdown")
		}
	}

	// Root exit ends the poweroff wait, but worker teardown and output draining must
	// finish before callers read the process result or release session resources.
	<-cleaned

	return nil
}

func waitGuestShutdown(ctx context.Context, disconnected <-chan struct{}, fuseDisconnected <-chan string, commandExited, exited, shutdown <-chan struct{}, logger *slog.Logger) error {
	select {
	case <-commandExited:
		return nil
	case <-exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-disconnected:
		logger.Info("network_disconnected", "shutdown_requested", channelClosed(shutdown))
	case target := <-fuseDisconnected:
		if !channelClosed(commandExited) && !channelClosed(shutdown) && !channelClosed(exited) {
			return fmt.Errorf("FUSE relay for %s disconnected unexpectedly", target)
		}

		return nil
	}

	// Poweroff stops guest helpers before the VM exits.
	timer := time.NewTimer(networkShutdownGrace)
	defer timer.Stop()

	select {
	case <-exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-commandExited:
		return nil
	case <-shutdown:
		return nil
	case <-timer.C:
		return errors.New("guest network disconnected without VM shutdown")
	}
}

func maintenanceArgs(machine *appconfig.Machine, address string, boot machineBoot, exportDirectory, modloop string) ([]string, error) {
	layout := baseMachine(machine, boot)

	// exec.Command quotes OS arguments. OpenVMM's compound values have no
	// escaping syntax, so reject delimiters that would change their meaning.
	if strings.ContainsAny(layout.disk, ",;\x00") || !balancedBrackets(layout.disk) {
		return nil, fmt.Errorf("OpenVMM cannot represent disk path %q: commas, semicolons, NUL and unbalanced brackets are unsupported", layout.disk)
	}

	if strings.ContainsAny(address, ",=\x00") {
		return nil, fmt.Errorf("OpenVMM cannot represent console path %q: commas, equals signs and NUL are unsupported", address)
	}

	if strings.ContainsAny(modloop, ",;\x00") || !balancedBrackets(modloop) {
		return nil, fmt.Errorf("OpenVMM cannot represent modloop path %q: commas, semicolons, NUL and unbalanced brackets are unsupported", modloop)
	}

	if strings.ContainsAny(exportDirectory, ",\x00") {
		return nil, fmt.Errorf("OpenVMM cannot represent export path %q: commas and NUL are unsupported", exportDirectory)
	}

	system := "type=1,manufacturer=" + firmwareVendor + ",product=" + systemProduct + ",version=" + firmwareVersion + ",family=" + systemFamily + ",uuid=" + layout.boot.systemUUID
	disk := "file:" + layout.disk

	baseArgs := []string{
		"--smbios", "type=0,vendor=" + firmwareVendor + ",version=" + firmwareVersion + ",date=" + firmwareDate + ",release=" + firmwareVersion,
		"--smbios", system,
		"--processors", strconv.FormatUint(layout.processors, 10),
		"--memory", strconv.FormatUint(layout.memoryMiB, 10) + "M",
		"--kernel", layout.kernel,
		"--initrd", layout.boot.initrd,
		"--cmdline", layout.boot.cmdline,
		"--pcie-root-complex", pcieRootArgs,
		"--pcie-root-port", pcieRootName + ":" + diskPort,
		"--com" + strconv.Itoa(consolePort+1), "listen=" + address,
		"--guest-shutdown-action", "exit",
	}

	extra := 8

	if exportDirectory != "" {
		extra += 4
	}

	if modloop != "" {
		extra += 2
	}

	args := make([]string, 0, len(baseArgs)+extra)
	args = append(args, baseArgs...)

	args = append(args, "--nvme-pci", "id="+diskPort+",pcie_port="+diskPort, "--disk", disk+",on="+diskPort+",nsid="+strconv.Itoa(diskNamespace))

	if exportDirectory != "" {
		args = append(args, "--pcie-root-port", pcieRootName+":export", "--virtio-fs", "pcie_port=export:boot_export,"+exportDirectory)
	}

	args = append(args, "--pcie-root-port", pcieRootName+":net", "--virtio-net", "pcie_port=net:consomme")

	if modloop != "" {
		args = append(args, "--disk", "file:"+modloop+",ro,on="+diskPort+",nsid=2")
	}

	return args, nil
}

// A stop cancels optional startup work while the supervisor remains alive.
// Classify it before joining any errors from teardown.
func startupResult(ctx, startup context.Context, err error) error {
	if startup.Err() != nil && ctx.Err() == nil && errors.Is(err, context.Canceled) {
		return nil
	}

	return err
}

func startupError(ctx context.Context, exited <-chan struct{}, processErr *error, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	select {
	case <-exited:
		if *processErr != nil {
			return fmt.Errorf("OpenVMM exited before guest initialization: %w", *processErr)
		}

		return errors.New("OpenVMM exited before guest initialization")
	default:
		return err
	}
}

func balancedBrackets(value string) bool {
	depth := 0

	for _, char := range value {
		switch char {
		case '[':
			depth++
		case ']':
			depth--
			if depth < 0 {
				return false
			}
		}
	}

	return depth == 0
}

func channelClosed(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}
