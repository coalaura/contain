//go:build !windows

package terminal

import "github.com/coalaura/contain/internal/sessionwire"

func platformCapabilities(getenv func(string) string) sessionwire.Terminal {
	return sessionwire.Terminal{Term: "dumb"}
}
