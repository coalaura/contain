package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/coalaura/contain/internal/health"
	"golang.org/x/sys/unix"
)

func runHealthHelper(serving bool) error {
	if !serving {
		return startGuestService("--serve-health")
	}

	ready := os.NewFile(3, "ready")
	defer ready.Close()

	err := serveHealth(ready)
	if err != nil {
		fmt.Fprintln(ready, err)
	}

	return err
}

func serveHealth(ready *os.File) error {
	err := os.WriteFile("/proc/self/oom_score_adj", []byte("-1000"), 0)
	if err != nil {
		return err
	}

	control, err := os.OpenFile("/dev/ttyS0", os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}

	defer control.Close()

	err = configureSerial(int(control.Fd()))
	if err != nil {
		return err
	}

	collector := healthCollector{
		sample: health.Sample{
			MemoryKiB:   make(map[string]uint64, 10),
			VMEvents:    make(map[string]uint64, 8),
			Pressure:    make(map[string]health.Pressure, 6),
			TopMemory:   make([]health.Process, 0, 5),
			TopCPU:      make([]health.Process, 0, 5),
			Unavailable: make([]string, 0, 8),
		},
		previous: make(map[int]processCPU, healthProcessLimit),
		current:  make(map[int]processCPU, healthProcessLimit),
	}

	_, err = io.WriteString(ready, "ready\n")
	ready.Close()

	if err != nil {
		return err
	}

	encoder := json.NewEncoder(control)

	ticker := time.NewTicker(health.Interval)
	defer ticker.Stop()

	for {
		sample := collector.collect()

		control.SetWriteDeadline(time.Now().Add(5 * time.Second))

		err = encoder.Encode(sample)
		if err != nil {
			return err
		}

		<-ticker.C
	}
}
