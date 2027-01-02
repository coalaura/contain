package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	appconfig "github.com/coalaura/contain/internal/config"
	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/mount"
	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/pathutil"
	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/contain/internal/snapshot"
	"github.com/coalaura/contain/internal/terminal"
	"github.com/coalaura/contain/internal/vmrpc"
)

const (
	imageSupervisorArgument = "--contain-image-supervisor"
	supervisorLogTail       = 4096
)

type joinRequest struct {
	GUI         bool `json:"-"`
	Signature   string
	Ports       []string
	Mounts      []mount.Mount
	Command     string
	Interactive bool
	Terminal    sessionwire.Terminal
}

type vmIdentity struct {
	Machine     appconfig.Machine
	Kernel      string
	Initrd      string
	Disk        string
	Snapshots   []snapshot.Snapshot
	Credentials [32]byte
}

type imageSupervisor struct {
	mutex       sync.Mutex
	vm          vmStatus
	signature   string
	listener    net.Listener
	imageLock   *os.File
	credentials *network.Credentials
	network     *network.Service
	closing     bool
	count       int
	handlers    sync.WaitGroup
	acceptDone  chan struct{}
	stopped     chan struct{}
	result      error
	diskPercent int
	hotplug     chan struct{}
	boot        chan struct{}
	startup     []string
	progress    chan struct{}
	rpc         *vmrpc.Client
	fuse        *fuseServer
	guest       *sessionwire.Transport
	firstBus    int
	ports       [sessionwire.SessionPorts]bool
	sessions    map[string]*imageSession
	temporary   *hostTemporary
	snapshots   []string
}

type imageSession struct {
	desktop       desktopSlot
	desktopReady  <-chan error
	id            string
	info          sessionStatus
	done          chan struct{}
	last          bool
	cleanupFailed bool
	conn          net.Conn
	output        sessionwire.Writer
	startupIndex  int
	events        chan sessionwire.Frame
	cleaned       chan sessionwire.Frame
	stop          chan struct{}
	graceful      bool
	stopDeadline  time.Time
	once          sync.Once
	ports         []int
	mounts        []sessionwire.Mount
	failure       error
	temporary     string
}

type deadlineWriter struct {
	conn     consoleConn
	deadline time.Time
}

var (
	imageOwner           *imageSupervisor
	errSupervisorClosing = errors.New("image VM is shutting down")
)

func (writer deadlineWriter) Write(data []byte) (int, error) {
	deadline := time.Now().Add(sessionWriteTimeout)

	if !writer.deadline.IsZero() && writer.deadline.Before(deadline) {
		deadline = writer.deadline
	}

	err := writer.conn.SetWriteDeadline(deadline)
	if err != nil {
		return 0, err
	}

	return writer.conn.Write(data)
}

func (client *imageSession) close(graceful bool) {
	client.once.Do(func() {
		client.graceful = graceful
		client.stopDeadline = time.Now().Add(sessionCleanupGrace)
		close(client.stop)
	})
}

func (client *imageSession) drain(log io.Writer, deadline time.Time) error {
	client.output.Output = deadlineWriter{conn: client.conn, deadline: deadline}

	for len(client.events) > 0 {
		if !time.Now().Before(deadline) {
			return errors.New("session output drain timed out; output delivery incomplete")
		}

		pending := <-client.events
		if pending.Kind == "output" || pending.Kind == "stderr" {
			log.Write(pending.Data)
		}

		err := client.output.Write(pending)
		if err != nil {
			return fmt.Errorf("drain session output: %w", err)
		}
	}

	return nil
}

func (owner *imageSupervisor) accept() {
	defer close(owner.acceptDone)

	for {
		conn, err := owner.listener.Accept()
		if err != nil {
			return
		}

		owner.mutex.Lock()
		closing := owner.closing || channelClosed(session.requested)
		full := owner.count >= sessionwire.MaxSessions

		if !closing && !full {
			owner.count++
		}

		owner.mutex.Unlock()

		if closing || full {
			// Drain the framed join before replying. Closing between the header
			// and payload writes otherwise gives the frontend a broken pipe.
			conn.SetDeadline(time.Now().Add(sessionWriteTimeout))

			_, err = sessionwire.Read(conn)
			if err == nil {
				writer := sessionwire.Writer{Output: conn}
				writer.Write(joinRejection(closing))
			}

			conn.Close()

			continue
		}

		owner.handlers.Add(1)
		go owner.handle(conn)
	}
}

func joinRejection(closing bool) sessionwire.Frame {
	if closing {
		return sessionwire.Frame{Kind: "closing", Error: errSupervisorClosing.Error()}
	}

	return sessionwire.Frame{Kind: "error", Error: "image VM session limit reached"}
}

func (owner *imageSupervisor) handle(conn net.Conn) {
	defer owner.handlers.Done()

	client := &imageSession{
		id:      sessionlog.NewID(),
		done:    make(chan struct{}),
		conn:    conn,
		output:  sessionwire.Writer{Output: deadlineWriter{conn: conn}},
		events:  make(chan sessionwire.Frame, 64),
		cleaned: make(chan sessionwire.Frame, 1),
		stop:    make(chan struct{}),
	}

	defer conn.Close()
	defer owner.finished(client)

	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	frame, err := sessionwire.Read(conn)

	var request joinRequest

	if err == nil {
		err = json.Unmarshal(frame.Data, &request)
	}

	request.GUI = frame.Kind == "join-gui"
	if err == nil && ((frame.Kind != "join" && !request.GUI) || request.Signature != owner.signature) {
		err = errors.New("incompatible VM-wide settings: CPU, memory, --gpu, kernel, disk, filesystem, network, credentials, snapshots, startup cleanup, temporary storage and cache policies must match the running image. Stop the VM before changing these settings")
	}

	if err == nil {
		err = mount.Validate(request.Mounts)
	}

	if err == nil {
		err = validateNetworkShares(request.Mounts, nil)
	}

	if err == nil {
		client.info = describeSession(client.id, request.Mounts, request.Ports)

		owner.mutex.Lock()

		closing := owner.closing || channelClosed(session.requested)
		if !closing {
			owner.sessions[client.id] = client
		}

		owner.mutex.Unlock()

		if closing {
			client.output.Write(joinRejection(true))

			return
		}
	}

	if err != nil {
		client.output.Write(sessionwire.Frame{Kind: "error", Error: err.Error()})

		return
	}

	conn.SetReadDeadline(time.Time{})

	err = client.output.Write(sessionwire.Frame{Kind: "accepted", ID: client.id})
	if err != nil {
		return
	}

	go owner.receive(client)

	err = owner.waitForStartup(session.ctx, client, owner.hotplug)
	if channelClosed(client.stop) && (err == nil || errors.Is(err, context.Canceled)) {
		owner.exitSession(client, sessionwire.Frame{}, nil)

		return
	}

	if err != nil {
		client.output.Write(sessionwire.Frame{Kind: "error", Error: fmt.Sprintf("image VM startup failed: %v; logs: %s", err, paths.LogsDirectory)})

		return
	}

	terminalLog, err := sessionlog.New(paths.LogsDirectory, "contain-terminal-"+client.id+".log", config.Logs.MaxBytes())
	if err != nil {
		client.output.Write(sessionwire.Frame{Kind: "error", Error: err.Error()})

		return
	}

	defer terminalLog.Close()

	event, deliveryErr := owner.runSession(client, &request, terminalLog)
	client.cleanupFailed = deliveryErr != nil || event.Error != ""

	if event.Kind != "cleaned" {
		client.output.Output = deadlineWriter{conn: conn, deadline: time.Now().Add(sessionWriteTimeout)}
		client.output.Write(sessionwire.Frame{Kind: "error", Error: deliveryErr.Error()})

		return
	}

	// Bound the entire drain, rather than allowing every queued frame its
	// own deadline when a frontend has stopped consuming output.
	deliveryErr = errors.Join(deliveryErr, client.drain(terminalLog, time.Now().Add(shutdownGrace)))

	owner.exitSession(client, event, deliveryErr)
}

func (owner *imageSupervisor) exitSession(client *imageSession, event sessionwire.Frame, deliveryErr error) {
	event.DiskPercent = 0

	last := owner.finished(client)

	if event.Status == 0 && channelClosed(client.stop) {
		event.Status = interruptedStatus
	}

	if last {
		select {
		case <-owner.stopped:
			event.DiskPercent = owner.diskPercent

			if owner.result != nil {
				deliveryErr = errors.Join(deliveryErr, fmt.Errorf("VM shutdown: %w", owner.result))
			}
		case <-time.After(time.Until(session.requestedAt.Add(supervisorShutdownGrace))):
			deliveryErr = errors.Join(deliveryErr, errors.New("image VM shutdown exceeded deadline"))
		}
	}

	event.Kind = "exit"

	owner.mutex.Lock()
	deliveryErr = errors.Join(deliveryErr, client.failure)
	owner.mutex.Unlock()

	if deliveryErr != nil {
		if event.Error == "" {
			event.Error = deliveryErr.Error()
		} else {
			event.Error = fmt.Sprintf("%s: %v", event.Error, deliveryErr)
		}
	}

	client.output.Output = deadlineWriter{conn: client.conn, deadline: time.Now().Add(sessionWriteTimeout)}
	client.output.Write(event)
}

func (owner *imageSupervisor) runSession(client *imageSession, request *joinRequest, terminalLog io.Writer) (event sessionwire.Frame, result error) {
	gateway, err := owner.network.StartSession(session.ctx, client.id, request.Ports)
	if err != nil {
		return event, err
	}

	// After PID 1 stops its relays (or times out), revoke shares and close
	// the gateway independently so a stuck socket cannot delay filesystem cleanup.
	defer func() {
		var (
			closing    sync.WaitGroup
			networkErr error
			releaseErr error
		)

		if gateway != nil {
			closing.Go(func() {
				networkErr = gateway.Close()

				owner.mutex.Lock()
				cleaned := event.Kind == "cleaned" && event.Error == "" && client.failure == nil
				owner.mutex.Unlock()

				gateway.LogSessionEnd(cleaned || channelClosed(client.stop))
			})
		}

		if owner.fuse != nil {
			releaseErr = owner.fuse.release(client.mounts)
		}

		if event.Kind == "cleaned" && event.Error == "" && releaseErr == nil {
			releaseErr = owner.release(client)
		}

		closing.Wait()
		result = errors.Join(result, networkErr, releaseErr)
	}()

	directory := "/"

	if len(request.Mounts) > 0 {
		directory = request.Mounts[0].GuestPath
	}

	if config.Machine.Tmp.Backing == "host" {
		client.temporary, err = owner.temporary.create()
		if err != nil {
			return event, err
		}

		request.Mounts = append(request.Mounts, temporaryMount(client.temporary))
	}

	err = owner.attach(client, request.Mounts)
	if err != nil {
		if owner.fuse != nil {
			// FUSE reserves all shares atomically, before publishing any token.
			return event, errors.Join(err, owner.temporary.remove(client.temporary))
		}

		// A failed attach RPC may have committed. Keep its temporary directory
		// under the VM-owned root until VM teardown confirms all devices are gone.
		client.temporary = ""

		client.output.Write(sessionwire.Frame{Kind: "error", Error: err.Error()})
		client.close(false)
	}

	err = owner.waitForStartup(session.ctx, client, nil)
	if err != nil {
		client.close(false)

		// Once a device is attached, even a disconnected join needs the broker
		// to detach it before we can remove the device and reuse its port.
		select {
		case <-owner.boot:
		case <-owner.stopped:
			return event, err
		case <-session.ctx.Done():
			return event, err
		case <-time.After(time.Until(client.stopDeadline)):
			return event, errors.New("guest not ready for session cleanup; ports quarantined until VM shutdown")
		}
	}

	if !channelClosed(client.stop) {
		err = client.output.Write(sessionwire.Frame{Kind: "progress", Data: []byte("Preparing guest session...")})
		if err != nil {
			client.close(false)
		}
	}

	var desktop *sessionwire.Network

	if request.GUI && !channelClosed(client.stop) {
		var link *desktopLink

		link, err = client.desktop.start(owner.network, client.done)
		if err == nil {
			desktop = &link.endpoint
			client.desktopReady = link.ready
		}

		if err != nil {
			client.output.Write(sessionwire.Frame{Kind: "error", Error: err.Error()})
			client.close(false)
		}
	}

	if channelClosed(client.stop) {
		err = owner.guest.Write(sessionwire.Frame{Kind: "discard", ID: client.id, Mounts: client.mounts})
	} else {
		err = owner.guest.Write(sessionwire.Frame{
			Kind:        "open",
			ID:          client.id,
			Mounts:      client.mounts,
			Snapshots:   owner.snapshots,
			Command:     request.Command,
			Directory:   directory,
			Interactive: request.Interactive,
			GPU:         config.Machine.GPU,
			CheckDisk:   config.Machine.DiskWarningPercent != 0,
			Terminal:    request.Terminal,
			Tmp:         guestTemporaryPolicy(),
			Network:     gateway.Endpoint(),
			Desktop:     desktop,
		})

		if errors.Is(err, sessionwire.ErrFrameTooLarge) {
			// The devices are already attached, but the broker never saw the open.
			discardErr := owner.guest.Write(sessionwire.Frame{Kind: "discard", ID: client.id, Mounts: client.mounts})
			err = errors.Join(err, discardErr)
		}
	}

	if err != nil {
		client.close(false)

		cleaned, cleanupErr := owner.waitSession(client, terminalLog)

		return cleaned, errors.Join(err, cleanupErr)
	}

	return owner.waitSession(client, terminalLog)
}

func (owner *imageSupervisor) waitSession(client *imageSession, terminalLog io.Writer) (sessionwire.Frame, error) {
	var (
		deadline    <-chan time.Time
		deliveryErr error
	)

	stop := client.stop

	for {
		select {
		case err := <-client.desktopReady:
			client.desktopReady = nil

			if err != nil {
				// Keep an otherwise healthy shell available for reattachment.
				data := fmt.Appendf(nil, "desktop: %v\r\n", err)

				writeErr := client.output.Write(sessionwire.Frame{Kind: "stderr", Data: data})
				if writeErr != nil {
					deliveryErr = fmt.Errorf("deliver desktop error: %w", writeErr)
					client.close(false)
				}
			}

		case event := <-client.events:
			if event.Kind == "output" || event.Kind == "stderr" {
				terminalLog.Write(event.Data)
			}

			writeErr := client.output.Write(event)
			if writeErr != nil {
				deliveryErr = fmt.Errorf("deliver session output: %w", writeErr)
				client.close(false)
			}
		case event := <-client.cleaned:
			return event, deliveryErr
		case <-stop:
			stop = nil
			client.output.Output = deadlineWriter{conn: client.conn, deadline: client.stopDeadline}

			err := owner.guest.Write(sessionwire.Frame{Kind: "close", ID: client.id, Graceful: client.graceful})
			if err != nil {
				return sessionwire.Frame{}, errors.Join(deliveryErr, fmt.Errorf("request session cleanup: %w", err))
			}

			deadline = time.After(time.Until(client.stopDeadline))
		case <-deadline:
			return sessionwire.Frame{}, errors.Join(deliveryErr, errors.New("session teardown unconfirmed; remaining resources quarantined until VM shutdown"))
		case <-session.ctx.Done():
			return sessionwire.Frame{}, errors.Join(deliveryErr, errors.New("image supervisor stopped before session cleanup completed"))
		}
	}
}

func (owner *imageSupervisor) receive(client *imageSession) {
	defer client.close(false)

	for {
		frame, err := sessionwire.Read(client.conn)
		if err != nil || frame.Kind == "close" {
			return
		}

		switch frame.Kind {
		case "input":
			if len(frame.Data) > sessionwire.MaxInput {
				return
			}

			frame = sessionwire.Frame{Kind: "input", ID: client.id, Data: frame.Data}
		case "resize":
			frame = sessionwire.Frame{Kind: "resize", ID: client.id, Columns: frame.Columns, Rows: frame.Rows}
		case "eof":
			frame = sessionwire.Frame{Kind: "eof", ID: client.id}
		default:
			return
		}

		select {
		case <-owner.boot:
			err = owner.guest.WriteWait(frame)
			if err != nil {
				owner.mutex.Lock()
				client.failure = err
				owner.mutex.Unlock()

				return
			}
		default:
			return
		}
	}
}

func (owner *imageSupervisor) finished(client *imageSession) bool {
	owner.mutex.Lock()

	if channelClosed(client.done) {
		owner.mutex.Unlock()

		return false
	}

	delete(owner.sessions, client.id)
	owner.count--

	last := owner.count == 0
	client.last = last
	close(client.done)

	if last {
		owner.closing = true
	}

	owner.mutex.Unlock()

	if last {
		session.requestShutdown()
	}

	return last
}

func (owner *imageSupervisor) attach(client *imageSession, mounts []mount.Mount) error {
	if owner.fuse != nil {
		var err error

		client.mounts, err = owner.fuse.attach(mounts)
		return err
	}

	ctx, cancel := context.WithTimeout(session.ctx, 30*time.Second)
	defer cancel()

	client.mounts = make([]sessionwire.Mount, 0, len(mounts))
	client.ports = make([]int, 0, len(mounts))

	for index := range mounts {
		if channelClosed(client.stop) {
			return errors.New("session disconnected during attachment")
		}

		owner.mutex.Lock()
		port := -1

		for candidate, used := range owner.ports {
			if !used {
				port = candidate
				owner.ports[port] = true

				break
			}
		}

		owner.mutex.Unlock()

		if port < 0 {
			return errors.New("no free virtio-fs hotplug ports (active or quarantined)")
		}

		share := &mounts[index]
		tag := fmt.Sprintf("s%s_%d", client.id, index)
		request := rpcAddShare(fmt.Sprintf("session%d", port), tag, share.HostPath, share.Readonly)

		sent, err := owner.rpc.CallWithDelivery(ctx, "AddPcieDevice", request)
		if err != nil {
			if !sent {
				owner.releasePort(port)

				return fmt.Errorf("attach session share: %w", err)
			}

			// An interrupted RPC can have committed. Never recycle an ambiguous port.
			return fmt.Errorf("attach session share (port quarantined): %w", err)
		}

		client.ports = append(client.ports, port)
		client.mounts = append(client.mounts, sessionwire.Mount{Tag: tag, Path: share.GuestPath, Readonly: share.Readonly, PCIBus: owner.firstBus + port})
	}

	return nil
}

func (owner *imageSupervisor) release(client *imageSession) error {
	// Guest teardown and device removal share one deadline on disconnect.
	deadline := time.Now().Add(sessionCleanupGrace)

	if channelClosed(client.stop) {
		deadline = client.stopDeadline
	}

	ctx, cancel := context.WithDeadline(session.ctx, deadline)
	defer cancel()

	for _, port := range client.ports {
		err := owner.rpc.CallContext(ctx, "RemovePcieDevice", vmrpc.String(1, fmt.Sprintf("session%d", port)))
		if err != nil {
			return fmt.Errorf("remove session device (remaining ports quarantined): %w", err)
		}

		owner.releasePort(port)
	}

	return owner.temporary.remove(client.temporary)
}

func (owner *imageSupervisor) releasePort(port int) {
	owner.mutex.Lock()
	owner.ports[port] = false
	owner.mutex.Unlock()
}

func (owner *imageSupervisor) serveGuest(reader io.Reader) error {
	close(owner.boot)

	for {
		frame, err := sessionwire.Read(reader)
		if err != nil {
			return err
		}

		err = owner.guest.Receive(frame)
		if err != nil {
			return err
		}

		if frame.Kind == "ack" {
			continue
		}

		switch frame.Kind {
		case "ready", "output", "stderr", "error", "cleaned", "gui-error":
		default:
			return fmt.Errorf("invalid shared session frame kind %q", frame.Kind)
		}

		owner.mutex.Lock()
		client := owner.sessions[frame.ID]
		if client != nil && frame.Kind == "ready" {
			client.info.Ready = true
		}

		owner.mutex.Unlock()

		if client == nil {
			continue
		}

		if frame.Kind == "gui-error" {
			client.desktop.failed(frame.Network.Port, frame.Error)

			continue
		}

		if frame.Kind == "cleaned" {
			select {
			case client.cleaned <- frame:
			default:
			}

			continue
		}

		if frame.Kind == "error" {
			owner.mutex.Lock()
			client.failure = errors.Join(client.failure, errors.New(frame.Error))
			owner.mutex.Unlock()

			continue
		}

		select {
		case client.events <- frame:
		default:
			owner.mutex.Lock()
			client.failure = sessionwire.ErrQueueFull
			owner.mutex.Unlock()

			client.close(false)
		}
	}
}

func initializeImageSupervisor() error {
	err := isolateSupervisor()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())

	session = &supervisedSession{
		ctx:           ctx,
		cancel:        cancel,
		requested:     make(chan struct{}),
		processExited: make(chan struct{}),
		done:          make(chan struct{}),
		controlReady:  make(chan *terminal.Resize, 1),
		sizes:         make(chan [2]int, 1),
	}

	session.stdout = newSessionOutput(os.Stdout, session)
	session.stderr = newSessionOutput(os.Stderr, session)

	imageOwner = &imageSupervisor{
		hotplug:    make(chan struct{}),
		boot:       make(chan struct{}),
		acceptDone: make(chan struct{}),
		stopped:    make(chan struct{}),
		sessions:   make(map[string]*imageSession, sessionwire.MaxSessions),
	}

	os.Args = append(os.Args[:1], os.Args[2:]...)

	go session.watch()

	return nil
}

func persistentSignature(mounts []mount.Mount, snapshots []snapshot.Snapshot) (string, error) {
	credentials, err := config.Machine.Network.LoadCredentials(paths.DataDirectory, mounts)
	if err != nil {
		return "", err
	}

	credentialKey, err := credentials.CompatibilityKey()
	if err != nil {
		return "", err
	}

	if imageOwner != nil {
		imageOwner.credentials = credentials
	}

	machine := config.Machine
	machine.Command = ""
	machine.Network.Ports = nil

	if len(snapshots) == 0 {
		snapshots = nil
	}

	identity := vmIdentity{Machine: machine, Kernel: machine.Kernel, Initrd: machine.Initrd, Disk: machine.Disk, Snapshots: snapshots, Credentials: credentialKey}

	data, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}

	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func supervisorDirectory(imageDirectory string) (string, error) {
	canonical, err := filepath.EvalSymlinks(imageDirectory)
	if err != nil {
		return "", err
	}

	digest := sha256.Sum256([]byte(canonical))
	return filepath.Join(os.TempDir(), "ct-"+hex.EncodeToString(digest[:10])), nil
}

func persistentEndpoint() (string, error) {
	directory, err := supervisorDirectory(config.Machine.Directory)
	if err != nil {
		return "", err
	}

	endpoint := filepath.Join(directory, "ctl")

	err = pathutil.ValidateSocketPaths(endpoint)
	if err != nil {
		return "", err
	}

	err = os.MkdirAll(directory, 0700)
	if err != nil {
		return "", err
	}

	err = checkSessionDirectory(directory, true)
	return endpoint, err
}

func runImageOwner(ctx context.Context, mounts []mount.Mount, snapshots []snapshot.Snapshot) error {
	var err error

	for index := range snapshots {
		target := snapshots[index].GuestPath
		if strings.HasPrefix(target, "/workspace/") || strings.HasPrefix(target, "/projects/") {
			imageOwner.snapshots = append(imageOwner.snapshots, target)
		}
	}

	imageOwner.signature, err = persistentSignature(mounts, snapshots)
	if err != nil {
		return err
	}

	return imageOwner.run(ctx, nil, snapshots, "", false)
}

func (owner *imageSupervisor) run(ctx context.Context, mounts []mount.Mount, snapshots []snapshot.Snapshot, command string, temporary bool) error {
	endpoint, err := persistentEndpoint()
	if err != nil {
		return err
	}

	// Windows locks the working directory until process exit, which can
	// outlast the final session and the image lock. Keep both paths free.
	if !temporary {
		err = os.Chdir(filepath.Dir(endpoint))
		if err != nil {
			return fmt.Errorf("set image supervisor working directory: %w", err)
		}
	}

	// Acquire ownership before touching a stale endpoint. This also serializes
	// orphaned startups if their launching frontend died during discovery.
	owner.imageLock, err = image.Lock(config.Machine.Directory)
	if err != nil {
		return err
	}

	defer owner.imageLock.Close()

	owner.vm = vmStatus{
		ID:         sessionlog.NewID(),
		Started:    time.Now(),
		Filesystem: config.Machine.Filesystem,
		Temporary:  temporary,
	}

	if temporary {
		owner.vm.Sessions = []sessionStatus{describeSession(owner.vm.ID, mounts, config.Machine.Network.Ports)}
	} else {
		owner.listener, err = listenSupervisor(endpoint)
		if err != nil {
			return err
		}

		defer owner.listener.Close()
	}

	// Management must remain available at the session limit and must never
	// count as a pending join or keep the last session alive.
	management, err := listenSupervisor(filepath.Join(filepath.Dir(endpoint), "mgr"))
	if err != nil {
		return err
	}

	managementDone := make(chan struct{})
	go owner.manage(management, managementDone)

	if !temporary {
		go owner.accept()

		timer := time.AfterFunc(60*time.Second, owner.stopIfEmpty)
		defer timer.Stop()
	}

	networkOutput, result := owner.runVM(ctx, mounts, snapshots, command, temporary)

	// Retire both endpoints before releasing ownership so old listeners
	// cannot unlink the next supervisor's sockets.
	management.Close()
	<-managementDone

	if !temporary {
		owner.listener.Close()
		<-owner.acceptDone
	}

	owner.imageLock.Close()
	owner.result = result
	close(owner.stopped)

	if !temporary {
		session.cancel()
	}

	completed := make(chan struct{})

	go func() {
		owner.handlers.Wait()
		close(completed)
	}()

	select {
	case <-completed:
	case <-time.After(sessionShutdownGrace):
		result = errors.Join(result, errors.New("session transports did not close after VM shutdown"))
	}

	if networkOutput != nil {
		result = errors.Join(result, networkOutput.Close())
	}

	// Management waits for VM cleanup. Only the command frontend should
	// receive an interrupted exit status, including a stop before launch.
	if temporary && result == nil && channelClosed(session.requested) {
		return guestExitError(interruptedStatus)
	}

	return result
}

func (owner *imageSupervisor) stopIfEmpty() {
	owner.mutex.Lock()

	empty := owner.count == 0
	if empty {
		owner.closing = true
	}

	owner.mutex.Unlock()

	if empty {
		session.requestShutdown()
	}
}

func listenSupervisor(endpoint string) (net.Listener, error) {
	err := os.Remove(endpoint)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	return net.Listen("unix", endpoint)
}

func connectImage(ctx context.Context, request joinRequest) (net.Conn, error) {
	timer := log.NewTimer(time.Millisecond)
	defer timer.Done()

	endpoint, err := persistentEndpoint()
	if err != nil {
		return nil, err
	}

	directory := filepath.Dir(endpoint)

	lock, err := os.OpenFile(filepath.Join(directory, "discovery.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}

	defer lock.Close()

	deadline := time.Now().Add(60 * time.Second)

	for {
		locked, lockErr := image.TryLock(lock)
		if lockErr != nil {
			return nil, fmt.Errorf("lock image supervisor discovery: %w", lockErr)
		}

		if locked {
			break
		}

		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil, fmt.Errorf("image supervisor discovery canceled or timed out; supervisor log: %s; VM logs: %s", filepath.Join(directory, "supervisor.log"), paths.LogsDirectory)
		}

		time.Sleep(50 * time.Millisecond)
	}

	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}

	dialer := net.Dialer{Timeout: time.Second}

	conn, err := dialer.DialContext(ctx, "unix", endpoint)
	if err == nil {
		timer.Step("Joining existing image VM...")

		// Only an explicit pre-admission rejection proves the command cannot
		// run. Never replay a join on a transport error or missing reply.
		conn, err = joinImage(conn, data, request.GUI)
		if !errors.Is(err, errSupervisorClosing) {
			return conn, err
		}
	}

	// Keep discovery serialized until the retiring owner releases the disk.
	retiring := errors.Is(err, errSupervisorClosing)

	for {
		err = checkDiscovery(ctx, deadline)
		if err != nil {
			return nil, err
		}

		imageLock, lockErr := image.Lock(config.Machine.Directory)
		if lockErr == nil {
			imageLock.Close()

			break
		}

		if !retiring || !errors.Is(lockErr, image.ErrBusy) {
			return nil, fmt.Errorf("image is busy or its supervisor is unavailable: %w; supervisor log: %s; VM logs: %s", lockErr, filepath.Join(directory, "supervisor.log"), paths.LogsDirectory)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}

	timer.Step("Starting image supervisor...")

	conn, err = startImageSupervisor(ctx, endpoint, deadline)
	if err != nil {
		return nil, err
	}

	return joinImage(conn, data, request.GUI)
}

func checkDiscovery(ctx context.Context, deadline time.Time) error {
	err := ctx.Err()
	if err != nil {
		return err
	}

	if !time.Now().Before(deadline) {
		return fmt.Errorf("image supervisor discovery: %w", context.DeadlineExceeded)
	}

	return nil
}

func startImageSupervisor(ctx context.Context, endpoint string, deadline time.Time) (net.Conn, error) {
	directory := filepath.Dir(endpoint)

	executable, executableErr := os.Executable()
	if executableErr != nil {
		return nil, executableErr
	}

	command := exec.Command(executable)

	err := configureImageSupervisor(command)
	if err != nil {
		return nil, err
	}

	command.Args = append([]string{executable, imageSupervisorArgument}, os.Args[1:]...)

	output, outputErr := os.OpenFile(filepath.Join(directory, "supervisor.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if outputErr != nil {
		return nil, outputErr
	}

	command.Stdout = output
	command.Stderr = output

	// Discovery may expire while the previous owner releases the disk.
	// Once started, the supervisor must outlive the requesting frontend.
	err = checkDiscovery(ctx, deadline)
	if err == nil {
		err = command.Start()
	}

	if err != nil {
		output.Close()

		return nil, err
	}

	exited := make(chan error, 1)

	go func() {
		exited <- command.Wait()
	}()

	output.Close()

	discovery, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	dialer := net.Dialer{Timeout: time.Second}
	delay := 5 * time.Millisecond

	retry := time.NewTimer(delay)
	defer retry.Stop()

	for {
		select {
		case <-discovery.Done():
			return nil, fmt.Errorf("wait for image supervisor: %w; supervisor log: %s; VM logs: %s", discovery.Err(), output.Name(), paths.LogsDirectory)
		case exitErr := <-exited:
			return nil, supervisorStartupError(output.Name(), exitErr)
		case <-retry.C:
		}

		conn, dialErr := dialer.DialContext(discovery, "unix", endpoint)
		if dialErr == nil {
			return conn, nil
		}

		delay = min(2*delay, 50*time.Millisecond)
		retry.Reset(delay)
	}
}

func supervisorStartupError(path string, exitErr error) error {
	message := supervisorDiagnostic(path)
	if message == "" && exitErr != nil {
		message = exitErr.Error()
	}

	if message == "" {
		message = "exited before accepting connections"
	}

	return fmt.Errorf("image supervisor startup failed: %s; supervisor log: %s; VM logs: %s", message, path, paths.LogsDirectory)
}

// The supervisor may fail before it opens the session socket. Read only
// the final diagnostic after Wait, while discovery still owns the log.
func supervisorDiagnostic(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}

	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return ""
	}

	var tail [supervisorLogTail]byte

	count, err := file.ReadAt(tail[:], max(0, info.Size()-supervisorLogTail))
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}

	text := strings.TrimSpace(ansiCSI.ReplaceAllString(string(tail[:count]), ""))
	line := strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:])

	if strings.HasPrefix(line, ">") || strings.HasPrefix(line, "->") {
		return ""
	}

	return strings.TrimSpace(strings.TrimPrefix(line, "!!"))
}

func joinImage(conn net.Conn, data []byte, gui bool) (net.Conn, error) {
	writer := sessionwire.Writer{Output: deadlineWriter{conn: conn}}

	// Older supervisors must reject GUI admission before starting a command.
	kind := "join"

	if gui {
		kind = "join-gui"
	}

	err := writer.Write(sessionwire.Frame{Kind: kind, Data: data})
	if err != nil {
		conn.Close()

		return nil, err
	}

	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	response, err := sessionwire.Read(conn)
	conn.SetReadDeadline(time.Time{})

	if err != nil {
		conn.Close()

		return nil, err
	}

	if response.Kind == "accepted" {
		return conn, nil
	}

	conn.Close()

	if response.Kind == "closing" {
		return nil, errSupervisorClosing
	}

	return nil, fmt.Errorf("join image supervisor: %s", response.Error)
}
