package terminal

import (
	"testing"

	"github.com/coalaura/contain/internal/sessionwire"
)

type capabilityCase struct {
	name     string
	output   bool
	term     string
	color    string
	inferred sessionwire.Terminal
	want     sessionwire.Terminal
}

func TestCapabilities(t *testing.T) {
	cases := []capabilityCase{
		{name: "truecolor", output: true, term: "xterm-256color", color: "truecolor", want: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}},
		{name: "24bit", output: true, term: "xterm-direct", color: "24bit", want: sessionwire.Terminal{Term: "xterm-direct", ColorTerm: "24bit"}},
		{name: "256 colors", output: true, term: "xterm-256color", want: sessionwire.Terminal{Term: "xterm-256color"}},
		{name: "multiplexer", output: true, term: "screen-256color", inferred: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}, want: sessionwire.Terminal{Term: "screen-256color"}},
		{name: "inferred", output: true, inferred: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}, want: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}},
		{name: "preserved color", output: true, color: "24bit", inferred: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}, want: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "24bit"}},
		{name: "unknown", output: true, want: sessionwire.Terminal{Term: "dumb"}},
		{name: "dumb", output: true, term: "dumb", color: "truecolor", want: sessionwire.Terminal{Term: "dumb"}},
		{name: "invalid term", output: true, term: "xterm\nINJECTED=yes", color: "truecolor", want: sessionwire.Terminal{Term: "dumb"}},
		{name: "invalid color", output: true, term: "xterm", color: "truecolor; command", want: sessionwire.Terminal{Term: "xterm"}},
		{name: "redirected", term: "xterm-256color", color: "truecolor", inferred: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}, want: sessionwire.Terminal{Term: "dumb"}},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			getenv := func(name string) string {
				switch name {
				case "TERM":
					return test.term
				case "COLORTERM":
					return test.color
				default:
					t.Fatalf("unexpected host environment access: %s", name)

					return ""
				}
			}

			got := detectCapabilities(test.output, getenv, func(func(string) string) sessionwire.Terminal {
				return test.inferred
			})

			if got != test.want {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}
