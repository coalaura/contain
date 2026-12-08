package sessionwire

import "strings"

// Terminal is the complete allowlist of host environment values sent to a session.
type Terminal struct {
	Term      string
	ColorTerm string
}

func (terminal Terminal) Normalize() Terminal {
	if !validTerminalValue(terminal.Term) {
		terminal.Term = "dumb"
	}

	if terminal.Term == "dumb" || !validTerminalValue(terminal.ColorTerm) {
		terminal.ColorTerm = ""
	}

	return terminal
}

func (terminal Terminal) Environment(base []string) []string {
	terminal = terminal.Normalize()

	environment := make([]string, 0, len(base)+2)

	for _, entry := range base {
		if !strings.HasPrefix(entry, "TERM=") && !strings.HasPrefix(entry, "COLORTERM=") {
			environment = append(environment, entry)
		}
	}

	environment = append(environment, "TERM="+terminal.Term)

	if terminal.ColorTerm != "" {
		environment = append(environment, "COLORTERM="+terminal.ColorTerm)
	}

	return environment
}

func validTerminalValue(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}

	for _, character := range value {
		letter := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
		digit := character >= '0' && character <= '9'

		if !letter && !digit && character != '-' && character != '_' && character != '.' && character != '+' {
			return false
		}
	}

	return true
}
