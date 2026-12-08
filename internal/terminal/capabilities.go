package terminal

import (
	"os"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/term"
)

func DetectCapabilities() sessionwire.Terminal {
	return detectCapabilities(term.IsTerminal(int(os.Stdout.Fd())), os.Getenv, platformCapabilities)
}

func detectCapabilities(outputTerminal bool, getenv func(string) string, infer func(func(string) string) sessionwire.Terminal) sessionwire.Terminal {
	if !outputTerminal {
		return sessionwire.Terminal{Term: "dumb"}
	}

	capabilities := sessionwire.Terminal{Term: getenv("TERM"), ColorTerm: getenv("COLORTERM")}

	// An explicit terminal type can describe a less capable intermediary, such
	// as screen or tmux. Only infer capabilities when it has not been supplied.
	if capabilities.Term == "" {
		inferred := infer(getenv)
		capabilities.Term = inferred.Term

		if capabilities.ColorTerm == "" {
			capabilities.ColorTerm = inferred.ColorTerm
		}
	}

	return capabilities.Normalize()
}
