package sessionwire

import (
	"bytes"
	"slices"
	"testing"
)

func TestTerminalSessions(t *testing.T) {
	base := []string{"PATH=/usr/bin", "TERM=linux", "COLORTERM=truecolor", "TERM=xterm"}
	original := slices.Clone(base)

	terminals := []Terminal{
		{Term: "xterm-256color", ColorTerm: "truecolor"},
		{Term: "screen-256color"},
		{Term: "dumb"},
		{},
	}

	for _, terminal := range terminals {
		var transport bytes.Buffer

		writer := Writer{Output: &transport}

		err := writer.Write(Frame{Kind: "open", Terminal: terminal})
		if err != nil {
			t.Fatal(err)
		}

		request, err := Read(&transport)
		if err != nil {
			t.Fatal(err)
		}

		if request.Terminal != terminal {
			t.Fatalf("terminal lost in protocol: %+v", request.Terminal)
		}

		want := []string{"PATH=/usr/bin", "TERM=" + terminal.Normalize().Term}

		if terminal.ColorTerm != "" {
			want = append(want, "COLORTERM="+terminal.ColorTerm)
		}

		got := request.Terminal.Environment(base)
		if !slices.Equal(got, want) {
			t.Fatalf("session environment: got %q, want %q", got, want)
		}

		if !slices.Equal(base, original) {
			t.Fatal("session modified shared environment")
		}
	}
}
