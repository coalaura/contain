package main

import (
	"os/exec"
	"testing"

	"github.com/coalaura/contain/internal/sessionwire"
)

func TestTemporaryTerminalEnvironment(t *testing.T) {
	terminals := []sessionwire.Terminal{
		{Term: "xterm-256color", ColorTerm: "truecolor"},
		{Term: "screen-256color"},
		{Term: "dumb"},
		{},
	}

	for _, capabilities := range terminals {
		command := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", sessionTerminalScript(capabilities)+`; printf '%s:%s' "$TERM" "${COLORTERM-unset}"`)
		command.Env = []string{"TERM=linux", "COLORTERM=truecolor"}

		output, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}

		capabilities = capabilities.Normalize()

		color := capabilities.ColorTerm
		if color == "" {
			color = "unset"
		}

		want := capabilities.Term + ":" + color
		if string(output) != want {
			t.Fatalf("temporary environment: got %q, want %q", output, want)
		}
	}
}
