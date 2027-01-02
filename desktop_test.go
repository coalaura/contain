package main

import (
	"context"
	"strings"
	"testing"
)

func TestViewerReady(t *testing.T) {
	err := viewerReady(strings.NewReader("display diagnostic\nready\n"))
	if err != nil {
		t.Fatal(err)
	}

	details := []string{"", "expected RFB 3.8\n"}

	for _, detail := range details {
		err := viewerReady(strings.NewReader(detail))
		if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(detail)) {
			t.Fatal("missing startup failure", err)
		}
	}
}

func TestDesktopFailureMatchesViewer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var slot desktopSlot

	link := &desktopLink{ready: make(chan error, 1), cancel: cancel}
	link.endpoint.Port = 1101
	slot.active.Store(link)

	slot.failed(1100, "stale")

	if ctx.Err() != nil || len(link.ready) != 0 {
		t.Fatal("late failure reached the new viewer")
	}

	slot.failed(1101, "cache transfer failed")

	if ctx.Err() == nil || len(link.ready) != 1 {
		t.Fatal("pending viewer still waiting for a connection")
	}

	err := <-link.ready
	if err == nil || err.Error() != "cache transfer failed" {
		t.Fatalf("wrong attachment error: %v", err)
	}
}
