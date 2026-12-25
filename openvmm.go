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

	systemUUID, err := image.SystemUUID(machine.Disk)
	if err != nil {
		return machineBoot{}, fmt.Errorf("load system UUID: %w", err)
	}

	boot := machineBoot{systemUUID: systemUUID, legacyBlock: !nvme}

	if boot.legacyBlock {
		boot.cmdline = "root=/dev/vda rootfstype=ext4 rootflags=rw console=hvc0 modules=virtio_pci,virtio_blk,ext4"
	} else {
		boot.cmdline = "root=/dev/nvme0n1 rootfstype=ext4 rootflags=rw console=hvc0 modules=virtio_pci,nvme,ext4"
	}

	return boot, nil
}

func RunOpenVMM(ctx context.Context, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string, temporary bool) error {
	if channelClosed(session.requested) {
		return nil
	}

	var (
		lock *os.File
		err  error
	)

	if imageOwner != nil {
		lock = imageOwner.imageLock
	} else {
		lock, err = image.Lock(config.Machine.Directory)
		if err != nil {
			return err
		}

		defer lock.Close()
	}

	if channelClosed(session.requested) {
		return nil
	}

	cacheMaintained, err := cleanStartup(ctx, temporary)
	if err != nil {
		return err
	}

	sessionID := sessionlog.NewID()

	output, err := sessionlog.New(paths.LogsDirectory, "contain-"+sessionID+".log", config.Logs.MaxBytes())
	if err != nil {
		return fmt.Errorf("create session log: %w", err)
	}

	log.Subf("Session log: %s\n", output.Name())

	networkOutput, err := sessionlog.New(paths.LogsDirectory, "contain-network-"+sessionID+".log", config.Logs.MaxBytes())
	if err != nil {
		return errors.Join(fmt.Errorf("create network log: %w", err), output.Close())
	}

	log.Subf("Network log: %s\n", networkOutput.Name())

	healthOutput, err := sessionlog.New(paths.LogsDirectory, "contain-health-"+sessionID+".log", config.Logs.MaxBytes())
	if err != nil {
		return errors.Join(fmt.Errorf("create health log: %w", err), output.Close(), networkOutput.Close())
	}

	log.Subf("Health log: %s\n", healthOutput.Name())

	logger := slog.New(slog.NewJSONHandler(healthOutput, nil))

	session.events.setOutput(healthOutput)

	logger.Info("session_start", "processors", config.Machine.Processors, "memory_gib", config.Machine.Memory)

	err = runOpenVMM(ctx, sessionID, output, networkOutput, logger, mounts, snapshots, command, temporary, cacheMaintained)

	if errors.Is(err, errFuseShutdown) {
		// The OS releases locks when the supervisor exits, even if a worker is
		// stuck in the kernel. Leave a fail-closed marker in the existing lock.
		_, markErr := lock.WriteString("FUSE worker shutdown could not be confirmed. Verify all FUSE workers have exited before clearing this file.\n")
		err = errors.Join(err, markErr, lock.Sync())
	}

	if err != nil {
		fmt.Fprintln(output, err)
	}

	logger.Info("session_end", "error", err)

	session.events.setOutput(nil)

	closeErr := output.Close()
	networkCloseErr := networkOutput.Close()
	healthCloseErr := healthOutput.Close()

	return errors.Join(err, closeErr, networkCloseErr, healthCloseErr)
}

func runOpenVMM(ctx context.Context, sessionID string, output, networkOutput io.Writer, logger *slog.Logger, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string, temporary, cacheMaintained bool) (result error) {
	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	logStartupStep(timer, "Preparing VM...")

	startupCtx, stopStartup := session.startupContext(ctx)
	defer stopStartup()

	if startupCtx.Err() != nil {
		return startupCtx.Err()
	}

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

	adapter := ""

	if config.Machine.Network.InspectHTTPS() {
		adapter = config.Machine.Network.Credentials
	}

	var credentials *network.Credentials

	if imageOwner != nil {
		credentials = imageOwner.credentials
	} else {
		credentials, err = network.LoadCredentials(adapter, paths.DataDirectory)
		if err != nil {
			return err
		}
	}

	if startupCtx.Err() != nil {
		return startupCtx.Err()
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

	exports := mounts

	if temporaryDirectory != "" {
		if strings.ContainsAny(temporaryDirectory, ",\x00") {
			return fmt.Errorf("OpenVMM cannot represent temporary directory %q: commas and NUL are unsupported", temporaryDirectory)
		}

		exports = append(exports, temporaryMount(temporaryDirectory))
	}

	var (
		guestMounts      []sessionwire.Mount
		fuseDisconnected chan string
	)

	if config.Machine.Filesystem == "fuse" {
		if imageOwner == nil {
			fuseDisconnected = make(chan string, 1)
		}

		server, listenErr := startFuseServer(service.Path(), fuseDisconnected)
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

	address, cleanup, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanup()

	healthAddress, cleanupHealth, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanupHealth()

	logStartupStep(timer, "Preparing guest environment...")

	helperDirectory, cleanupHelper, err := prepareGuestHelper(config.Machine.Directory, publicCA, cacheMaintained, guestMounts)
	if err != nil {
		return err
	}

	defer cleanupHelper()

	resizeAddress, cleanupResize, err := consoleAddress()
	if err != nil {
		return err
	}

	defer cleanupResize()

	if startupCtx.Err() != nil {
		return startupCtx.Err()
	}

	if len(snapshots) > 0 {
		logStartupStep(timer, "Preparing snapshots...")
	}

	snapshotDirectory, cleanupSnapshots, err := snapshot.Prepare(config.Machine.Directory, snapshots)
	if err != nil {
		return err
	}

	defer cleanupSnapshots()

	boot, err := guestBoot(&config.Machine)
	if err != nil {
		return err
	}

	var (
		args            []string
		rpcAddress      string
		sessionsAddress string
	)

	if imageOwner != nil {
		var (
			cleanupRPC      func()
			cleanupSessions func()
		)

		rpcAddress, cleanupRPC, err = privateConsoleAddress()
		if err != nil {
			return err
		}

		defer cleanupRPC()

		sessionsAddress, cleanupSessions, err = privateConsoleAddress()
		if err != nil {
			return err
		}

		defer cleanupSessions()

		args = []string{"--rpc", "path=" + rpcAddress + ",transport=ttrpc"}
	} else {
		args, err = openVMMArgs(boot, address, resizeAddress, healthAddress, helperDirectory, snapshotDirectory, service.Path(), exports, temporary)
		if err != nil {
			return err
		}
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
		return startupCtx.Err()
	}

	processExited := session.processExited

	logStartupStep(timer, "Starting VM...")

	logger.Info("vm_started", "pid", os.Getpid(), "embedded", true)

	exited := make(chan struct{})

	var (
		processErr error
		networkErr error
	)

	go func() {
		processErr = embedded.Run(processCtx, args, output)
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

		// Run only returns once native VM execution has stopped. A gateway
		// timeout is reportable but does not retain the image or its shares.
		result = errors.Join(result, networkErr)

		warnDiskUsage(output)
	}()

	log.Subln("Connecting to guest console...")

	if imageOwner != nil {
		connection, connectErr := connectVMRPC(startupCtx, rpcAddress)
		if connectErr != nil {
			return connectErr
		}

		imageOwner.rpc = vmrpc.New(connection)
		defer imageOwner.rpc.Close()

		configuration := persistentVMConfig(boot, address, healthAddress, resizeAddress, sessionsAddress, helperDirectory, snapshotDirectory, service.Path())

		err = imageOwner.rpc.Call("CreateVM", vmrpc.Bytes(1, configuration))
		if err != nil {
			return fmt.Errorf("OpenVMM RPC VM creation is required for persistent sessions: %w", err)
		}

		err = imageOwner.rpc.Call("ResumeVM", nil)
		if err != nil {
			return err
		}
	}

	con, err := ConnectConsole(consoleCtx, address, output)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	defer con.Close()

	logStartupStep(timer, "Initializing guest...")

	// Authentication and the helper export are needed to bring up the shutdown
	// channel. Optional initialization starts only after that channel is ready.
	err = InitializeGuest(consoleCtx, con, config.Machine.Login, mounts)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	control, err := startTerminalResize(consoleCtx, con, resizeAddress, -1)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	defer control.Close()

	session.setControl(control)

	startupComplete := false

	defer func() {
		if !startupComplete && channelClosed(session.requested) {
			result = relayTerminal(ctx, con, exited, session.stdout)

			// A guest may close its console before poweroff finishes. The original
			// shutdown deadline still owns escalation, not startup's cleanup defer.
			<-exited
			result = errors.Join(result, processErr)
		}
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
	}

	err = copyGuestSnapshots(startupCtx, con, snapshots)
	if err != nil {
		return startupError(ctx, exited, &processErr, err)
	}

	if channelClosed(session.requested) {
		return nil
	}

	logStartupStep(timer, "Configuring guest network...")

	err = initializeGuestNetwork(startupCtx, con)
	if err != nil {
		return err
	}

	if channelClosed(session.requested) {
		return nil
	}

	stopHealth := startGuestHealth(startupCtx, con, healthAddress, logger)
	defer stopHealth()

	if config.Machine.Cache.Enabled {
		if cacheMaintained {
			logStartupStep(timer, "Starting guest cache maintenance...")
		} else {
			logStartupStep(timer, "Maintaining guest caches...")
		}

		err = con.runShell(startupCtx, guestResizeCommand+" --cache")
		if err != nil {
			return fmt.Errorf("initialize guest cache maintenance: %w", err)
		}
	}

	if gateway != nil {
		err = gateway.WaitReady(startupCtx)
		if err != nil {
			return err
		}
	}

	if adapter == "opencode" {
		if channelClosed(session.requested) {
			return nil
		}

		err = con.runShell(startupCtx, "export OPENCODE_AUTH_CONTENT="+shellQuote(credentials.Placeholder()))
		if err != nil {
			return err
		}

		if credentials.Configuration() != "" {
			err = con.runShell(startupCtx, "export OPENCODE_CONFIG_CONTENT="+shellQuote(credentials.Configuration()))
			if err != nil {
				return err
			}
		}
	}

	// A fast command may power off before its readiness marker is read. Keep
	// draining buffered console output even after the OpenVMM process exits.
	if channelClosed(session.requested) {
		return nil
	}

	if imageOwner != nil {
		startupComplete = true
		timer.Done()

		return runSharedGuest(consoleCtx, con, sessionsAddress, exited, &processErr)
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

func connectVMRPC(ctx context.Context, address string) (net.Conn, error) {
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
			return nil, fmt.Errorf("OpenVMM RPC service unavailable: %w", err)
		case <-time.After(100 * time.Millisecond):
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

func openVMMArgs(boot machineBoot, address, resizeAddress, healthAddress, helperDirectory, snapshotDirectory, vsockPath string, mounts []mount.Mount, temporary bool) ([]string, error) {
	if strings.ContainsAny(resizeAddress, ",=\x00") {
		return nil, fmt.Errorf("OpenVMM cannot represent resize channel path %q: commas, equals signs and NUL are unsupported", resizeAddress)
	}

	if healthAddress == "" || strings.ContainsAny(healthAddress, ",=\x00") {
		return nil, errors.New("invalid health channel path")
	}

	if strings.ContainsAny(helperDirectory, ",\x00") {
		return nil, fmt.Errorf("OpenVMM cannot represent guest helper path %q: commas and NUL are unsupported", helperDirectory)
	}

	if strings.ContainsAny(snapshotDirectory, ",\x00") {
		return nil, fmt.Errorf("OpenVMM cannot represent snapshot directory %q: commas and NUL are unsupported", snapshotDirectory)
	}

	if helperDirectory == "" || vsockPath == "" || strings.ContainsRune(vsockPath, '\x00') {
		return nil, errors.New("normal sessions require a guest helper and vsock gateway")
	}

	args, err := machineArgs(&config.Machine, address, boot, temporary, 4*len(mounts)+10)
	if err != nil {
		return nil, err
	}

	if resizeAddress != "" {
		args = append(args, "--com2", "listen="+resizeAddress)
	}

	for index, argument := range args {
		if argument == "--com1" {
			args[index+1] = "listen=" + healthAddress

			break
		}
	}

	args = append(args, "--pcie-root-port", "rc0:guest", "--virtio-fs", "pcie_port=guest:contain_guest,"+helperDirectory+",ro")
	args = append(args, "--pcie-root-port", "rc0:vsock", "--virtio-vsock-path", vsockPath, "--virtio-vsock-bus", "pcie:vsock")

	if snapshotDirectory != "" {
		args = append(args, "--pcie-root-port", "rc0:snapshots", "--virtio-fs", "pcie_port=snapshots:contain_snapshots,"+snapshotDirectory+",ro")
	}

	if config.Machine.Filesystem == "fuse" {
		return args, nil
	}

	for index := range mounts {
		mount := &mounts[index]

		port := "fs" + strconv.Itoa(index)
		options := ""

		if mount.Readonly {
			options = ",ro"
		}

		args = append(args, "--pcie-root-port", "rc0:"+port, "--virtio-fs", "pcie_port="+port+":"+mount.Tag+","+mount.HostPath+options)
	}

	return args, nil
}

func machineArgs(machine *appconfig.Machine, address string, boot machineBoot, temporary bool, extra int) ([]string, error) {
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

	if temporary {
		disk = "memdiff:" + disk
	}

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
