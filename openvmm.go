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
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	embedded "github.com/coalaura/contain/internal/openvmm"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
	"github.com/coalaura/contain/internal/vmrpc"
)

const (
	firmwareVendor  = "OEM"
	firmwareVersion = "1.0"
	firmwareDate    = "01/01/2024"
	systemProduct   = "Desktop"
	systemSerial    = "Default string"
	systemSKU       = "Default string"
)

type machineBoot struct {
	cmdline     string
	systemUUID  string
	legacyBlock bool
}

func guestBoot(machine *appconfig.Machine) (machineBoot, error) {
	nvme, err := image.HasNVMe(machine.Initrd)
	if err != nil {
		return machineBoot{}, fmt.Errorf("inspect initramfs %q for NVMe: %w", machine.Initrd, err)
	}

	boot := machineBoot{legacyBlock: !nvme}

	if boot.legacyBlock {
		boot.cmdline = "root=/dev/vda"
	} else {
		boot.cmdline = "root=/dev/nvme0n1"
	}

	// OpenVMM supports type 1 PCI configuration. Avoid probing ECAM for
	// every hotplug port while keeping ACPI routing and PCI discovery.
	boot.cmdline += " rootflags=rw console=hvc0 pci=nommconf"

	return boot, nil
}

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

	// Only the initramfs is read in parallel. Join before releasing the
	// image lock, including on early return from host preparation.
	var (
		inspect sync.WaitGroup
		boot    machineBoot
		bootErr error
	)

	inspect.Go(func() {
		boot, bootErr = guestBoot(&config.Machine)
	})

	defer inspect.Wait()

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

	sockets, err := newVMSockets(service, temporary)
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

	helper := bootstrapShare{tag: "contain_guest"}
	staging := bootstrapShare{tag: "contain_snapshots"}

	// On startup failure, stop the VM before deleting any still-attached exports.
	defer func() {
		result = errors.Join(result, staging.cleanup(), helper.cleanup())
	}()

	var guestAuth guestCredentials

	// Shared images can receive regular joins even when started with --plain.
	if config.Machine.Network.InspectHTTPS() && (!session.plain || imageOwner != nil) {
		guestAuth, err = prepareGuestCredentials(credentials.Accounts)
		if err != nil {
			return fmt.Errorf("prepare guest credentials: %w", err)
		}
	}

	helper.directory, err = prepareGuestHelper(config.Machine.Directory, publicCA, guestAuth, guestMounts)
	if err != nil {
		return err
	}

	if startupCtx.Err() != nil {
		return ctx.Err()
	}

	bootstrap := make([]*bootstrapShare, 0, 2)
	bootstrap = append(bootstrap, &helper)

	if len(snapshots) > 0 {
		logStartupStep(timer, "Preparing snapshots...")

		staging.directory, err = snapshot.Prepare(config.Machine.Directory, snapshots)
		if err != nil {
			return err
		}

		bootstrap = append(bootstrap, &staging)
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
		processErr    error
		networkErr    error
		commandExited <-chan struct{}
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

		gateway.LogSessionEnd(channelClosed(commandExited) || channelClosed(session.requested))

		if result == nil && processErr != nil && !errors.Is(processErr, context.Canceled) {
			result = processErr
		}

		// Run only returns once native VM execution has stopped. A gateway
		// timeout is reportable but does not retain the image or its shares.
		result = errors.Join(result, networkErr)

		warnDiskUsage(output)
	}()

	log.Subln("Connecting to guest console...")

	connection, err := connectVMRPC(startupCtx, sockets.rpc, processExited)
	if err != nil {
		return startupResult(ctx, startupCtx, startupError(ctx, processExited, &processErr, err))
	}

	client := vmrpc.New(connection)
	defer client.Close()

	if imageOwner != nil {
		imageOwner.rpc = client
	}

	configuration := vmConfig(boot, sockets, bootstrap, exports, temporary)

	err = client.CallContext(startupCtx, "CreateVM", vmrpc.Bytes(1, configuration))
	if err != nil {
		return startupResult(ctx, startupCtx, fmt.Errorf("create OpenVMM VM: %w", err))
	}

	// Validated joins can now use the removable ports. Don't hold up ResumeVM
	// waiting for a frontend: later joins can still hotplug during guest boot.
	if imageOwner != nil && imageOwner.fuse == nil {
		close(imageOwner.hotplug)
	}

	// Only dynamically added devices can be removed. Attach while paused so
	// Linux discovers both exports during its initial PCI scan.
	for _, share := range bootstrap {
		err = client.CallContext(startupCtx, "AddPcieDevice", rpcAddShare(share.tag, share.tag, share.directory, true))
		if err != nil {
			return startupResult(ctx, startupCtx, fmt.Errorf("attach %s device: %w", share.tag, err))
		}
	}

	err = client.CallContext(startupCtx, "ResumeVM", nil)
	if err != nil {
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

	con, err := ConnectConsole(consoleCtx, sockets.console, output)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	defer con.Close()

	logStartupStep(timer, "Initializing guest...")

	// Authentication and the helper export are needed to bring up the shutdown
	// channel. Optional initialization starts only after that channel is ready.
	err = InitializeGuest(consoleCtx, con, config.Machine.Login)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	control, err := startTerminalResize(consoleCtx, con, sockets.resize, -1)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	defer control.Close()

	session.setControl(control)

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

	err = initializeGuestMounts(startupCtx, con, mounts)
	if err != nil {
		return err
	}

	if channelClosed(session.requested) {
		return nil
	}

	if len(snapshots) > 0 {
		logStartupStep(timer, "Copying snapshots into guest...")

		err = copyGuestSnapshots(startupCtx, con, snapshots)
		if err != nil {
			return startupError(ctx, exited, &processErr, err)
		}

		err = staging.release(startupCtx, client)
		if err != nil {
			return err
		}
	}

	if channelClosed(session.requested) {
		return nil
	}

	logStartupStep(timer, "Configuring guest network...")

	err = initializeGuestNetwork(startupCtx, con, guestAuth)
	if err != nil {
		return err
	}

	err = helper.release(startupCtx, client)
	if err != nil {
		return err
	}

	if channelClosed(session.requested) {
		return nil
	}

	logStartupStep(timer, "Starting guest services...")

	inspection.Wait()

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
		broker, err := connectSessionBroker(startupCtx, con, sockets.sessions)
		if err != nil {
			return err
		}

		defer broker.Close()

		startupComplete = true
		timer.Done()

		return runSharedGuest(consoleCtx, broker, exited, &processErr)
	}

	err = con.setupSessionTerminal(startupCtx, session.terminal, output)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	err = con.startCommand(startupCtx, command)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	startupComplete = true
	status := newGuestStatusWriter(session.stdout, con.exitMarker)
	commandExited = status.exited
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

	err = waitConsoleShutdown(ctx, processExited, exited, shutdownRequested, shutdownGrace)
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

func waitConsoleShutdown(ctx context.Context, processExited, cleaned, requested <-chan struct{}, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-processExited:
	case <-cleaned:
	case <-requested:
		// The host shutdown controller owns the deadline even if hvc0 closes early.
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
	case <-exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-disconnected:
		logger.Info("network_disconnected", "shutdown_requested", channelClosed(shutdown))
	case target := <-fuseDisconnected:
		// The shell reports its exit before poweroff stops the relays. Allow
		// the console marker to catch up with the independent VSOCK stream.
		select {
		case <-commandExited:
		case <-shutdown:
		case <-exited:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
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
	case <-shutdown:
		select {
		case <-exited:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-timer.C:
		return errors.New("guest network disconnected without VM shutdown")
	}
}

func machineArgs(machine *appconfig.Machine, address string, boot machineBoot, extra int) ([]string, error) {
	// exec.Command quotes OS arguments. OpenVMM's compound values have no
	// escaping syntax, so reject delimiters that would change their meaning.
	if strings.ContainsAny(machine.Disk, ",;\x00") || !balancedBrackets(machine.Disk) {
		return nil, fmt.Errorf("OpenVMM cannot represent disk path %q: commas, semicolons, NUL and unbalanced brackets are unsupported", machine.Disk)
	}

	if strings.ContainsAny(address, ",=\x00") {
		return nil, fmt.Errorf("OpenVMM cannot represent console path %q: commas, equals signs and NUL are unsupported", address)
	}

	system := "type=1,manufacturer=" + firmwareVendor + ",product=" + systemProduct + ",version=" + firmwareVersion + ",serial=" + systemSerial + ",sku=" + systemSKU + ",family=" + systemProduct

	if boot.systemUUID != "" {
		system += ",uuid=" + boot.systemUUID
	}

	disk := "file:" + machine.Disk

	baseArgs := []string{
		"--smbios", "type=0,vendor=" + firmwareVendor + ",version=" + firmwareVersion + ",date=" + firmwareDate + ",release=1.0",
		"--smbios", system,
		"--processors", strconv.Itoa(machine.Processors),
		"--memory", fmt.Sprintf("%dG", machine.Memory),
		"--kernel", machine.Kernel,
		"--initrd", machine.Initrd,
		"--cmdline", boot.cmdline,
		"--pcie-root-complex", "rc0",
		"--pcie-root-port", "rc0:disk",
		"--pcie-root-port", "rc0:console",
		"--com1", "none",
		"--virtio-console", "listen=" + address,
		"--virtio-console-pcie-port", "console",
		"--guest-shutdown-action", "exit",
	}

	args := make([]string, 0, len(baseArgs)+4+extra)
	args = append(args, baseArgs...)

	if boot.legacyBlock {
		args = append(args, "--virtio-blk", disk+",pcie_port=disk")
	} else {
		args = append(args, "--nvme-pci", "id=disk,pcie_port=disk", "--disk", disk+",on=disk,nsid=1")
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
