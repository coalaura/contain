package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/coalaura/contain/internal/image"
	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/urfave/cli/v3"
)

const (
	statusUsage = "contain status [--image NAME]"
	stopUsage   = "contain stop [--image NAME] SESSION | contain stop --image NAME"
)

type runningVM struct {
	vmStatus
	image    string
	endpoint string
}

func status(ctx context.Context, command *cli.Command) error {
	if command.Args().Present() {
		return fmt.Errorf("unexpected argument %q", command.Args().First())
	}

	machines, err := runningVMs(ctx, command)
	if err != nil {
		return err
	}

	if len(machines) == 0 {
		_, err = fmt.Fprintln(command.Writer, "No running VMs.")
		return err
	}

	writer := tabwriter.NewWriter(command.Writer, 0, 4, 2, ' ', 0)

	fmt.Fprintln(writer, "IMAGE\tVM\tMODE\tVM UPTIME\tSESSION\tUPTIME\tSTATE\tFILESYSTEM\tWORKSPACE\tPORTS")

	for index := range machines {
		machine := &machines[index]
		mode := "persistent"

		if machine.Temporary {
			mode = "temporary"
		}

		slices.SortFunc(machine.Sessions, func(left, right sessionStatus) int {
			return left.Started.Compare(right.Started)
		})

		if len(machine.Sessions) == 0 {
			machine.Sessions = []sessionStatus{{ID: "-", Workspace: "-"}}
		}

		for _, info := range machine.Sessions {
			state := "active"

			if machine.Stopping || info.Stopping {
				state = "stopping"
			} else if !info.Ready {
				state = "starting"
			}

			ports := strings.Join(info.Ports, ", ")
			if ports == "" {
				ports = "-"
			}

			fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", machine.image, machine.ID, mode, uptime(machine.Started), info.ID, uptime(info.Started), state, machine.Filesystem, statusField(info.Workspace), statusField(ports))
		}
	}

	return writer.Flush()
}

func stopSession(ctx context.Context, command *cli.Command) error {
	whole := command.NArg() == 0
	prefix := command.Args().First()

	if whole && !command.IsSet("image") || !whole && (command.NArg() != 1 || !validIDPrefix(prefix)) {
		return errors.New("expected a session ID or an explicit image: " + stopUsage)
	}

	machines, err := runningVMs(ctx, command)
	if err != nil {
		return err
	}

	var (
		target     *runningVM
		identifier string
	)

	for index := range machines {
		machine := &machines[index]

		if whole {
			target = machine

			break
		}

		for _, info := range machine.Sessions {
			if !strings.HasPrefix(info.ID, prefix) {
				continue
			}

			if target != nil {
				return fmt.Errorf("ambiguous session ID %q; use a longer ID or --image NAME", prefix)
			}

			target = machine
			identifier = info.ID
		}
	}

	if target == nil {
		if whole {
			return fmt.Errorf("no running VM for image %q", command.String("image"))
		}

		return fmt.Errorf("no running session matching %q", prefix)
	}

	request := sessionwire.Frame{Kind: "stop", ID: target.ID, Data: []byte(identifier)}

	if whole {
		request.Kind = "stop-vm"
	}

	_, err = managementRequest(ctx, target.endpoint, request, frontendShutdownGrace+sessionWriteTimeout)
	if err != nil {
		return fmt.Errorf("stop %s: %w", target.image, err)
	}

	if whole {
		_, err = fmt.Fprintf(command.Writer, "Stopped VM %s (%s).\n", target.ID, target.image)
	} else {
		_, err = fmt.Fprintf(command.Writer, "Stopped session %s (%s).\n", identifier, target.image)
	}

	return err
}

func runningVMs(ctx context.Context, command *cli.Command) ([]runningVM, error) {
	filter := command.String("image")

	if command.IsSet("image") {
		err := image.ValidateName(filter)
		if err != nil {
			return nil, err
		}
	}

	directory, err := image.Directory()
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	machines := make([]runningVM, 0, len(entries))

	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || filter != "" && filter != name || image.ValidateName(name) != nil {
			continue
		}

		machine, err := inspectVM(ctx, directory, name)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, supervisorRefused) || errors.Is(err, io.EOF) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("inspect image %q: %w", name, err)
		}

		machines = append(machines, machine)
	}

	return machines, nil
}

func inspectVM(ctx context.Context, directory, name string) (runningVM, error) {
	private, err := supervisorDirectory(filepath.Join(directory, name))
	if err != nil {
		return runningVM{}, err
	}

	err = checkSessionDirectory(private, false)
	if err != nil {
		return runningVM{}, err
	}

	machine := runningVM{image: name, endpoint: filepath.Join(private, "mgr")}

	info, err := os.Lstat(machine.endpoint)
	if err != nil {
		return runningVM{}, err
	}

	if info.Mode()&os.ModeSocket == 0 {
		return runningVM{}, os.ErrNotExist
	}

	data, err := managementRequest(ctx, machine.endpoint, sessionwire.Frame{Kind: "status"}, time.Second)
	if err != nil {
		return runningVM{}, err
	}

	err = json.Unmarshal(data, &machine.vmStatus)
	return machine, err
}

func managementRequest(ctx context.Context, endpoint string, request sessionwire.Frame, timeout time.Duration) ([]byte, error) {
	dialer := net.Dialer{Timeout: time.Second}

	conn, err := dialer.DialContext(ctx, "unix", endpoint)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, fmt.Errorf("supervisor unavailable or already stopped: %w", err)
	}

	defer conn.Close()

	cancel := context.AfterFunc(ctx, func() {
		conn.Close()
	})

	defer cancel()

	conn.SetDeadline(time.Now().Add(timeout))
	writer := sessionwire.Writer{Output: conn}

	err = writer.Write(request)
	if err != nil {
		return nil, err
	}

	response, err := sessionwire.Read(conn)
	if err != nil {
		return nil, err
	}

	if response.Kind == "error" {
		return nil, errors.New(response.Error)
	}

	if response.Kind != request.Kind {
		return nil, errors.New("unexpected supervisor response")
	}

	return response.Data, nil
}

func uptime(start time.Time) string {
	if start.IsZero() {
		return "-"
	}

	return max(0, time.Since(start)).Truncate(time.Second).String()
}

func statusField(value string) string {
	if strings.ContainsFunc(value, unicode.IsControl) {
		return strconv.Quote(value)
	}

	return value
}

func validIDPrefix(value string) bool {
	return value != "" && len(value) <= 12 && strings.Trim(value, "0123456789abcdef") == ""
}

func managedImageFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:    "image",
		Aliases: []string{"i"},
		Usage:   "Select a running image by `NAME`",
	}
}
