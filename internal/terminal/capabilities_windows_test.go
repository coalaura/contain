package terminal

import (
	"testing"

	"github.com/coalaura/contain/internal/sessionwire"
)

type windowsCapabilityCase struct {
	name    string
	session string
	program string
	vt      bool
	want    sessionwire.Terminal
}

func TestWindowsCapabilities(t *testing.T) {
	cases := []windowsCapabilityCase{
		{name: "Windows Terminal", session: "session-id", want: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}},
		{name: "WezTerm", program: "WezTerm", want: sessionwire.Terminal{Term: "xterm-256color", ColorTerm: "truecolor"}},
		{name: "VT only", vt: true, want: sessionwire.Terminal{Term: "ansi"}},
		{name: "unknown program", program: "unknown", want: sessionwire.Terminal{Term: "dumb"}},
		{name: "unknown console", want: sessionwire.Terminal{Term: "dumb"}},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got := windowsCapabilities(func(name string) string {
				switch name {
				case "WT_SESSION":
					return test.session
				case "TERM_PROGRAM":
					return test.program
				default:
					t.Fatalf("unexpected host environment access: %s", name)

					return ""
				}
			}, test.vt)

			if got != test.want {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}
