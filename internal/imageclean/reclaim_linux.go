package imageclean

import (
	"os"

	"golang.org/x/sys/unix"
)

func prepareReclaim(_ *os.File) error {
	return nil
}

func punchHole(disk *os.File, offset, length int64) error {
	return unix.Fallocate(int(disk.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, offset, length)
}
