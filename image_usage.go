package main

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/coalaura/contain/internal/image"
)

func warnDiskUsage(output io.Writer) {
	if config.Machine.DiskWarningPercent == 0 {
		return
	}

	percent, err := image.DiskUsage(config.Machine.Disk)
	if err != nil {
		fmt.Fprintf(output, "Could not check image disk usage: %v\n", err)

		return
	}

	if imageOwner != nil {
		// Closing stopped publishes the offline reading to the last frontend.
		imageOwner.diskPercent = percent
	}

	warnDiskPercent(output, percent)
}

func warnDiskPercent(output io.Writer, percent int) {
	threshold := config.Machine.DiskWarningPercent
	if threshold == 0 || percent < threshold || percent > 100 {
		return
	}

	name := filepath.Base(config.Machine.Directory)

	log.Warnf("Image %q disk %d%% full.\n", name, percent)

	if output != nil {
		fmt.Fprintf(output, "Image %q disk %d%% full.\n", name, percent)
	}
}
