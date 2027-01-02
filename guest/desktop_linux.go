package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coalaura/contain/internal/guestgpu"
	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

const (
	desktopRoot    = "/run/d"
	desktopAddress = desktopRoot + "/rfb"
	desktopReady   = desktopRoot + "/ready"
	sharedDesktop  = runtimeRoot + "/desktop"
)

func dialDesktop(endpoint sessionwire.Network) (*os.File, error) {
	socket, err := connectGuestVSOCK(endpoint.Port, false)
	if err != nil {
		return nil, err
	}

	socket.SetWriteDeadline(time.Now().Add(5 * time.Second))

	_, err = io.WriteString(socket, endpoint.Token)
	if err != nil {
		socket.Close()

		return nil, err
	}

	return socket, nil
}

func temporaryDesktop(port, token string) error {
	number, err := strconv.ParseUint(port, 10, 32)
	if err != nil {
		return err
	}

	socket, err := dialDesktop(sessionwire.Network{Port: uint32(number), Token: token})
	if err != nil {
		return err
	}

	defer socket.Close()

	dir, err := os.Getwd()
	if err != nil {
		return err
	}

	_, err = launchGuestService(nil, socket, "--serve-desktop", dir)
	return err
}

// Use the broker for failures before the viewer handshake. Only the
// stream port is needed to correlate the request, never its secret token.
func desktopFailure(frame sessionwire.Frame, err error) sessionwire.Frame {
	return sessionwire.Frame{
		Kind:    "gui-error",
		ID:      frame.ID,
		Network: sessionwire.Network{Port: frame.Desktop.Port},
		Error:   err.Error(),
	}
}

// Only session init's pinned thread entered the private network namespace.
// Dial VSOCK in the original namespace, then join the workload's network
// before forking. Retire this thread so it cannot service another dial.
func attachGuestDesktop(endpoint sessionwire.Network, dir string, networkThread int) error {
	runtime.LockOSThread()

	socket, err := dialDesktop(endpoint)
	if err != nil {
		return err
	}

	defer socket.Close()

	ns, err := unix.Open(fmt.Sprintf("/proc/self/task/%d/ns/net", networkThread), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	defer unix.Close(ns)

	err = unix.Setns(ns, unix.CLONE_NEWNET)
	if err != nil {
		return err
	}

	// PID 1 already has a Wait4 loop. The supervisor reads readiness
	// directly from the desktop stream for subsequent attachments.
	cmd := exec.Command("/proc/self/exe", "--serve-desktop", dir)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	sink, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return err
	}

	defer sink.Close()

	cmd.ExtraFiles = []*os.File{sink, socket}

	err = cmd.Start()
	if err != nil {
		return err
	}

	cmd.Process.Release()

	return nil
}

type desktopArchive struct {
	bytes.Buffer
}

func (archive *desktopArchive) Write(data []byte) (int, error) {
	if archive.Len()+len(data) > 64<<20 {
		return 0, errors.New("desktop archive too large")
	}

	return archive.Buffer.Write(data)
}

func extractRuntime(input io.Reader, directory string) error {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}

	defer gz.Close()

	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}

	defer root.Close()

	files := tar.NewReader(gz)
	remaining := int64(128 << 20)

	for {
		header, err := files.Next()
		if errors.Is(err, io.EOF) {
			// Read through the gzip trailer to validate the checksum.
			_, err = io.Copy(io.Discard, gz)
			return err
		}

		if err != nil {
			return err
		}

		if header.Typeflag != tar.TypeReg || header.Size > remaining {
			return errors.New("invalid runtime archive")
		}

		remaining -= header.Size

		err = root.MkdirAll(path.Dir(header.Name), 0755)
		if err != nil {
			return err
		}

		file, err := root.OpenFile(header.Name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(header.Mode)&0755)
		if err != nil {
			return err
		}

		_, err = io.Copy(file, files)
		closeErr := file.Close()

		err = errors.Join(err, closeErr)
		if err != nil {
			return err
		}
	}
}

func receiveDesktop(socket *os.File, mode byte) (*desktopArchive, error) {
	_, err := socket.Write([]byte{mode})
	if err != nil {
		return nil, err
	}

	var archive desktopArchive

	err = sessionwire.ReceiveBootstrap(socket, &archive)
	if err != nil {
		return nil, err
	}

	return &archive, nil
}

func installDesktop(socket *os.File) error {
	_, err := os.Stat(desktopRoot + "/b/Xvnc")
	if err == nil {
		_, err = socket.Write([]byte{sessionwire.DesktopReady})
		return err
	}

	if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	temp, err := os.MkdirTemp("/run", "desktop-")
	if err != nil {
		return err
	}

	defer os.RemoveAll(temp)

	// Keep the RFB socket, XKB output, font cache and ready file private.
	entries, err := os.ReadDir(sharedDesktop)

	switch {
	case err == nil:
		for _, entry := range entries {
			err = os.Symlink(sharedDesktop+"/"+entry.Name(), temp+"/"+entry.Name())
			if err != nil {
				return err
			}
		}

		_, err = socket.Write([]byte{sessionwire.DesktopReady})
		if err != nil {
			return err
		}
	case errors.Is(err, os.ErrNotExist):
		// Temporary VMs have no broker and no other sessions.
		archive, err := receiveDesktop(socket, sessionwire.DesktopPrivate)
		if err != nil {
			return err
		}

		err = extractRuntime(archive, temp)
		if err != nil {
			return err
		}
	default:
		return err
	}

	err = os.Mkdir(temp+"/k", 0700)
	if err != nil {
		return err
	}

	return os.Rename(temp, desktopRoot)
}

func serveDesktop(dir string) (result error) {
	runtime.LockOSThread()

	unix.CloseOnExec(3)
	unix.CloseOnExec(4)

	ready := os.NewFile(3, "ready")
	defer ready.Close()

	err := unix.SetNonblock(4, true)
	if err != nil {
		return err
	}

	socket := os.NewFile(4, "desktop")
	defer socket.Close()

	writer := sessionwire.Writer{Output: socket}

	defer func() {
		if result != nil {
			fmt.Fprintln(ready, result)
			writer.Write(sessionwire.Frame{Kind: "error", Error: result.Error()})
		}
	}()

	err = unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		return err
	}

	err = restrictWorkload()
	if err != nil {
		return err
	}

	socket.SetDeadline(time.Now().Add(40 * time.Second))

	err = installDesktop(socket)
	if err != nil {
		return fmt.Errorf("install desktop: %w", err)
	}

	display, err := openDisplay(dir)
	if err != nil {
		return err
	}

	defer display.Close()

	err = writer.Write(sessionwire.Frame{Kind: "desktop"})
	if err != nil {
		return err
	}

	var ack [1]byte

	_, err = io.ReadFull(socket, ack[:])
	if err != nil {
		return err
	}

	if ack[0] != 1 {
		return errors.New("invalid viewer acknowledgment")
	}

	socket.SetDeadline(time.Time{})

	fmt.Fprintln(ready, "ready")

	ready.Close()

	done := make(chan struct{}, 2)

	go func() {
		io.Copy(display, socket)
		done <- struct{}{}
	}()

	go func() {
		io.Copy(socket, display)
		done <- struct{}{}
	}()

	<-done

	return nil
}

// Keep the X server's GLX provider independent of the client driver. The
// window manager and its children inherit Zink, even on a later attachment.
func desktopServer(env []string, gpu bool) ([]string, []string) {
	args := []string{
		":0", "-nolisten", "tcp", "-rfbport", "-1", "-rfbunixpath", desktopAddress,
		"-SecurityTypes", "None", "-AlwaysShared",
		"-geometry", "1280x800", "-depth", "24", "-FrameRate", "120",
		"-SendCutText=0", "-AcceptCutText=0", "-AcceptSetDesktopSize=1",
	}

	if !gpu {
		return env, append(args, "-extension", "GLX")
	}

	// Only direct clients should render. Xvnc needs swrast for GLX visuals.
	// Use its own libGL dispatch library instead of the client's libGL.
	server := make([]string, 0, len(env)+2)

	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")

		switch key {
		case "MESA_LOADER_DRIVER_OVERRIDE", "GALLIUM_DRIVER", "LD_LIBRARY_PATH":
			continue
		}

		server = append(server, entry)
	}

	server = append(server, "GALLIUM_DRIVER=softpipe", "MESA_LOADER_DRIVER_OVERRIDE=swrast")
	return server, append(args, "+extension", "GLX", "-iglx")
}

// Include the session path and the real read-only cache path. Sandboxed
// clients can resolve font symlinks before consulting XDG_DATA_DIRS.
func desktopEnvironment(env []string) []string {
	data := os.Getenv("XDG_DATA_DIRS")
	if data == "" {
		data = "/usr/local/share:/usr/share"
	}

	config := os.Getenv("XDG_CONFIG_DIRS")
	if config == "" {
		config = "/etc/xdg"
	}

	if os.Getenv("FONTCONFIG_FILE") == "" {
		env = append(env, "FONTCONFIG_FILE="+desktopRoot+"/fonts.conf")
	}

	dataDirs := "XDG_DATA_DIRS=" + desktopRoot + "/share:" + sharedDesktop + "/share:" + data
	configDirs := "XDG_CONFIG_DIRS=" + desktopRoot + "/xdg:" + config

	return append(env, "DISPLAY=:0", dataDirs, configDirs)
}

func openDisplay(dir string) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", desktopAddress, time.Second)
	if err == nil {
		return conn, nil
	}

	os.Remove(desktopAddress)

	env := append(desktopEnvironment(os.Environ()), "TERMINFO=/run/d/terminfo", "XDG_RUNTIME_DIR=/run/user/0")

	var (
		processes []*os.Process
		success   bool
	)

	defer func() {
		for _, p := range processes {
			if !success {
				p.Kill()
			}

			p.Release()
		}

		if !success && conn != nil {
			conn.Close()
		}
	}()

	start := func(name string, env []string, args ...string) error {
		cmd := exec.Command(desktopRoot+"/b/"+name, args...)
		cmd.Dir = dir
		cmd.Env = env

		err := cmd.Start()
		if err != nil {
			return err
		}

		processes = append(processes, cmd.Process)

		return nil
	}

	serverEnv, args := desktopServer(env, os.Getenv("VK_DRIVER_FILES") == guestgpu.Manifest)

	err = start("Xvnc", serverEnv, args...)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(10 * time.Second)

	for {
		conn, err = net.DialTimeout("unix", desktopAddress, time.Second)
		if err == nil {
			break
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("start Xvnc: %w", err)
		}

		time.Sleep(50 * time.Millisecond)
	}

	// The RFB listener can be ready long before the desktop. Wait for
	// the window manager's startup hook before admitting the first viewer.
	err = os.Remove(desktopReady)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	err = start("jwm", env, "-f", desktopRoot+"/jwm.xml")
	if err != nil {
		return nil, err
	}

	deadline = time.Now().Add(12 * time.Second)

	for {
		_, err = os.Stat(desktopReady)
		if err == nil {
			break
		}

		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}

		if time.Now().After(deadline) {
			return nil, errors.New("desktop window manager did not become ready")
		}

		time.Sleep(50 * time.Millisecond)
	}

	success = true

	return conn, nil
}
