package terminal

import (
	"os"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/windows"
)

func platformCapabilities(getenv func(string) string) sessionwire.Terminal {
	var mode uint32

	err := windows.GetConsoleMode(windows.Handle(os.Stdout.Fd()), &mode)
	virtualTerminal := err == nil && mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0

	return windowsCapabilities(getenv, virtualTerminal)
}

func windowsCapabilities(getenv func(string) string, virtualTerminal bool) sessionwire.Terminal {
	if getenv("WT_SESSION") != "" || getenv("TERM_PROGRAM") == "WezTerm" {
		return sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}
	}

	// VT processing alone does not establish support for 256 colors or RGB.
	if virtualTerminal {
		return sessionwire.Terminal{Term: "ansi"}
	}

	return sessionwire.Terminal{Term: "dumb"}
}
