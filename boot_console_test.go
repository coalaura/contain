package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coalaura/contain/internal/vmrpc"
)

const testBootOutput = "private boot output\r\n\x1b[32malpine lo\x1b[0mgin: "

type bootConsoleTimeoutTest struct {
	data   string
	detail string
}

func TestBootConsoleRelay(t *testing.T) {
	// SerialConfig.Config.connect is field 3. SerialRelay.connect is field 2.
	modes := []bool{false, true}

	for _, legacy := range modes {
		layout := machineLayout{boot: machineBoot{legacyConsole: legacy}, sockets: vmSockets{console: "tty", resize: "sz"}}
		wire, _ := vmConfig(&layout)

		serial, err := vmrpc.Field(wire, 4)
		if err != nil {
			t.Fatal(err)
		}

		want := []byte{0x1a, 6, 8, 1, 18, 2, 's', 'z'}

		if legacy {
			if !bytes.Contains(wire, []byte{10, 7, 10, 3, 't', 't', 'y', 16, 1}) {
				t.Fatal("hvc0 relay does not connect to Contain")
			}
		} else {
			want = append(want, 0x1a, 9, 8, 0, 18, 3, 't', 't', 'y', 24, 1)
		}

		if !bytes.Equal(serial, want) {
			t.Fatalf("legacy=%v: serial config %x, want %x", legacy, serial, want)
		}
	}
}

func TestOpenBootConsole(t *testing.T) {
	directory, err := os.MkdirTemp("", "ct-")
	if err != nil {
		t.Fatal(err)
	}

	defer os.RemoveAll(directory)

	path := filepath.Join(directory, "tty")

	var (
		peer     net.Conn
		creating bool
	)

	conn, err := openBootConsole(t.Context(), path, func() error {
		// Model OpenVMM connecting synchronously inside CreateVM.
		creating = true

		var err error

		peer, err = net.DialTimeout("unix", path, time.Second)
		return err
	})

	if peer != nil {
		defer peer.Close()
	}

	if errors.Is(err, os.ErrPermission) && !creating {
		t.Skipf("Unix sockets unavailable: %v", err)
	}

	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()

	err = conn.SetReadDeadline(time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}

	_, err = io.WriteString(peer, "login:")
	if err != nil {
		t.Fatal(err)
	}

	buffer := make([]byte, 6)
	_, err = io.ReadFull(conn, buffer)

	if err != nil || string(buffer) != "login:" {
		t.Fatalf("first data %q: %v", buffer, err)
	}

	extra, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		extra.Close()
		t.Fatal("listener still accepts connections after CreateVM")
	}
}

func TestBootConsoleLogin(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()

	var (
		health bytes.Buffer
		output bytes.Buffer
	)

	logger := slog.New(slog.NewJSONHandler(&health, nil))

	con := newConsole(host, &output)

	go io.WriteString(guest, testBootOutput)

	err := con.waitLoginPrompt(t.Context(), time.Second, logger, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	character, err := con.reader.ReadByte()
	if err != nil || character != ' ' || output.String() != testBootOutput {
		t.Fatalf("lost or duplicated read-ahead: %q, %v", output.String(), err)
	}

	events := health.String()
	if strings.Count(events, "console_first_byte") != 1 || !strings.Contains(events, "console_login_prompt") || strings.Contains(events, "private boot output") {
		t.Fatalf("unexpected health events %q", events)
	}
}

func TestBootConsoleTimeout(t *testing.T) {
	tests := []bootConsoleTimeoutTest{
		{"", "received no bytes"},
		{strings.Repeat("x", 9000), "received 9000 bytes"},
	}

	for _, test := range tests {
		host, guest := net.Pipe()

		var health bytes.Buffer

		logger := slog.New(slog.NewJSONHandler(&health, nil))

		if test.data != "" {
			go io.WriteString(guest, test.data)
		}

		err := newConsole(host, io.Discard).waitLoginPrompt(t.Context(), 200*time.Millisecond, logger, time.Now())
		guest.Close()
		host.Close()

		if !errors.Is(err, os.ErrDeadlineExceeded) || !strings.Contains(err.Error(), test.detail) {
			t.Fatalf("wrong timeout: %v", err)
		}

		if !strings.Contains(health.String(), "console_login_timeout") || strings.Contains(health.String(), "console_first_byte") != (test.data != "") {
			t.Fatalf("unexpected health events: %s", health.String())
		}
	}
}

func TestBootConsoleCancellation(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := newConsole(host, io.Discard).waitLoginPrompt(ctx, time.Second, slog.New(slog.DiscardHandler), time.Now())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation became a login timeout: %v", err)
	}
}
