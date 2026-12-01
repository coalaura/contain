//go:build !windows && !linux

package imageclean

import (
	"errors"
	"os"
)

func prepareReclaim(_ *os.File) error {
	return errors.New("offline cleanup currently requires Windows or Linux")
}

func punchHole(_ *os.File, _, _ int64) error {
	return errors.New("sparse reclamation is unsupported on this platform")
}
