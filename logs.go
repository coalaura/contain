package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/coalaura/contain/internal/sessionlog"
	"github.com/urfave/cli/v3"
)

const logsUsage = "contain logs [--type vm|terminal|network|health] [--tail N] [--follow] [ID]"

type savedLog struct {
	id       string
	kind     string
	modified time.Time
}

func logs(ctx context.Context, command *cli.Command) error {
	prefix := command.Args().First()
	kind := command.String("type")
	tail := command.Int("tail")
	follow := command.Bool("follow")

	switch kind {
	case "", "vm", "terminal", "network", "health":
	default:
		return errors.New("--type must be vm, terminal, network or health")
	}

	if tail < 0 {
		return errors.New("--tail requires a non-negative line count")
	}

	if command.NArg() > 1 || command.NArg() == 1 && !validIDPrefix(prefix) {
		return errors.New("expected one VM or session ID: " + logsUsage)
	}

	if prefix == "" && (command.IsSet("tail") || follow) {
		return errors.New("--tail and --follow require a VM or session ID")
	}

	if !command.IsSet("tail") {
		tail = -1
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	directory := filepath.Join(home, ".local", "contain", "logs")

	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var available []savedLog

	if prefix == "" {
		available = make([]savedLog, 0, len(entries))
	}

	selected := ""

	// ReadDir sorts names. Visit the current .log before its .1.log so
	// listings use the current modification time and include rotated-only logs.
	for _, entry := range slices.Backward(entries) {
		if !entry.Type().IsRegular() {
			continue
		}

		base, category, identifier := parseLogName(entry.Name())
		if base == "" || base == selected || !strings.HasPrefix(identifier, prefix) {
			continue
		}

		if kind != "" && category != kind {
			continue
		}

		if prefix == "" {
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			if err != nil {
				return err
			}

			available = append(available, savedLog{id: identifier, kind: category, modified: info.ModTime()})
			selected = base

			continue
		}

		if kind == "" && category != "vm" && category != "terminal" {
			continue
		}

		if selected != "" {
			return fmt.Errorf("ambiguous log ID %q; use a longer ID or --type", prefix)
		}

		selected = base
	}

	if prefix == "" {
		if len(available) == 0 {
			_, err = fmt.Fprintln(command.Writer, "No logs found.")
			return err
		}

		slices.SortFunc(available, func(left, right savedLog) int {
			return right.modified.Compare(left.modified)
		})

		writer := tabwriter.NewWriter(command.Writer, 0, 4, 2, ' ', 0)

		fmt.Fprintln(writer, "ID\tTYPE\tLAST MODIFIED")

		for _, item := range available {
			fmt.Fprintf(writer, "%s\t%s\t%s\n", item.id, item.kind, item.modified.Local().Format(time.DateTime))
		}

		return writer.Flush()
	}

	if selected == "" {
		return fmt.Errorf("no matching log for %q; use 'contain logs' to list available IDs and types", prefix)
	}

	return sessionlog.Read(ctx, command.Writer, filepath.Join(directory, selected+".log"), tail, follow)
}

func parseLogName(filename string) (string, string, string) {
	base, ok := strings.CutSuffix(filename, ".log")
	if !ok {
		return "", "", ""
	}

	base = strings.TrimSuffix(base, ".1")

	name, ok := strings.CutPrefix(base, "contain-")
	if !ok {
		return "", "", ""
	}

	category, identifier, named := strings.Cut(name, "-")
	if !named {
		category = "vm"
		identifier = name
	} else if category != "terminal" && category != "network" && category != "health" {
		return "", "", ""
	}

	if len(identifier) != 12 || !validIDPrefix(identifier) {
		return "", "", ""
	}

	return base, category, identifier
}
