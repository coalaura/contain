package main

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/coalaura/contain/internal/image"
)

func warnDiskUsage(output io.Writer) {
	threshold := config.Machine.DiskWarningPercent
	if threshold == 0 {
		return
	}

	percent, err := image.DiskUsage(config.Machine.Disk)
	if err != nil {
		fmt.Fprintf(output, "Could not check image disk usage: %v\n", err)

		return
	}

	if percent < threshold {
		return
	}

	name := filepath.Base(config.Machine.Directory)

	log.Warnf("Image %q disk %d%% full.\n", name, percent)
	fmt.Fprintf(output, "Image %q disk %d%% full.\n", name, percent)
}
