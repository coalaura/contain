package main

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/coalaura/contain/internal/sessionwire"
)

func TestStartupProgressReplayAndBroadcast(t *testing.T) {
	owner := imageSupervisor{boot: make(chan struct{})}
	owner.startupStep("Preparing VM...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	frontends := make([]net.Conn, 0, 2)
	completed := make(chan error, 2)

	for range 2 {
		frontend, supervisor := net.Pipe()
		defer frontend.Close()
		defer supervisor.Close()

		frontend.SetDeadline(time.Now().Add(5 * time.Second))
		frontends = append(frontends, frontend)

		client := &imageSession{output: sessionwire.Writer{Output: deadlineWriter{conn: supervisor}}, stop: make(chan struct{})}

		go func() {
			completed <- owner.waitForBoot(ctx, client)
		}()
	}

	// Neither frontend is reading yet; reporting a new stage must not wait
	// for either transport to drain its replayed progress.
	owner.startupStep("Starting VM...")

	for _, frontend := range frontends {
		assertStartupProgress(t, frontend, "Preparing VM...")
		assertStartupProgress(t, frontend, "Starting VM...")
	}

	owner.startupStep("Initializing guest...")

	for _, frontend := range frontends {
		assertStartupProgress(t, frontend, "Initializing guest...")
	}

	close(owner.boot)

	for range len(frontends) {
		err := <-completed
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartupProgressSkipsReadyVM(t *testing.T) {
	owner := imageSupervisor{boot: make(chan struct{})}
	owner.startupStep("Starting VM...")
	close(owner.boot)

	var output bytes.Buffer

	client := imageSession{output: sessionwire.Writer{Output: &output}}

	err := owner.waitForBoot(context.Background(), &client)
	if err != nil {
		t.Fatal(err)
	}

	if output.Len() != 0 {
		t.Fatal("joining a ready VM replayed old startup progress")
	}
}

func TestStartupProgressRejectsStoppedVM(t *testing.T) {
	owner := imageSupervisor{boot: make(chan struct{}), stopped: make(chan struct{})}
	close(owner.stopped)

	client := imageSession{}

	err := owner.waitForBoot(context.Background(), &client)
	if err == nil {
		t.Fatal("VM stopped before boot reported success")
	}
}

func assertStartupProgress(t *testing.T, input net.Conn, message string) {
	t.Helper()

	frame, err := sessionwire.Read(input)
	if err != nil {
		t.Fatal(err)
	}

	if frame.Kind != "progress" || string(frame.Data) != message {
		t.Fatalf("got %q %q, want progress %q", frame.Kind, frame.Data, message)
	}
}
