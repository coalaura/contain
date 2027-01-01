package main

import (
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
