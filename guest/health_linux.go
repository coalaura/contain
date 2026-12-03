package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/coalaura/contain/internal/health"
)

const healthProcessLimit = 8192

type processCPU struct {
	start uint64
	ticks uint64
}

type healthCollector struct {
	sample   health.Sample
	buffer   [64 * 1024]byte
	cpu      [8]uint64
	previous map[int]processCPU
	current  map[int]processCPU
	last     time.Time
}

func (collector *healthCollector) read(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}

	defer file.Close()

	count, err := io.ReadFull(file, collector.buffer[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}

	if count == len(collector.buffer) {
		return "", fmt.Errorf("proc record too large")
	}

	return string(collector.buffer[:count]), nil
}

func (collector *healthCollector) collect() *health.Sample {
	sample := &collector.sample
	sample.Unavailable = sample.Unavailable[:0]
	sample.UptimeSeconds = 0
	sample.Load1 = 0

	now := time.Now()

	if !collector.last.IsZero() {
		sample.IntervalSeconds = now.Sub(collector.last).Seconds()
	}

	collector.last = now

	collector.values("/proc/meminfo", sample.MemoryKiB, true)
	collector.values("/proc/vmstat", sample.VMEvents, false)
	collector.cpuSample()
	collector.pressureSample()
	collector.processes()

	data, err := collector.read("/proc/uptime")
	if err == nil {
		value, _, _ := strings.Cut(data, " ")
		sample.UptimeSeconds, _ = strconv.ParseFloat(value, 64)
	} else {
		sample.Unavailable = append(sample.Unavailable, "uptime")
	}

	data, err = collector.read("/proc/loadavg")
	if err == nil {
		value, _, _ := strings.Cut(data, " ")
		sample.Load1, _ = strconv.ParseFloat(value, 64)
	} else {
		sample.Unavailable = append(sample.Unavailable, "loadavg")
	}

	return sample
}

func (collector *healthCollector) values(path string, values map[string]uint64, memory bool) {
	clear(values)

	data, err := collector.read(path)
	if err != nil {
		collector.sample.Unavailable = append(collector.sample.Unavailable, path)

		return
	}

	for line := range strings.SplitSeq(data, "\n") {
		key, value, found := strings.Cut(line, " ")
		if !found {
			continue
		}

		key = strings.TrimSuffix(key, ":")
		wanted := key == "oom_kill" || key == "pswpin" || key == "pswpout" || key == "pgmajfault" || key == "allocstall_normal" || key == "allocstall_movable" || key == "pgscan_direct" || key == "pgsteal_direct"

		if memory {
			wanted = key == "MemTotal" || key == "MemAvailable" || key == "MemFree" || key == "SwapTotal" || key == "SwapFree" || key == "Dirty" || key == "Writeback" || key == "AnonPages" || key == "Cached" || key == "Slab"
		}

		if wanted {
			value = strings.TrimSpace(value)
			value, _, _ = strings.Cut(value, " ")
			values[key], _ = strconv.ParseUint(value, 10, 64)
		}
	}
}

func (collector *healthCollector) cpuSample() {
	sample := &collector.sample
	sample.CPUBusyPercent = 0
	sample.CPUWaitPercent = 0
	sample.CPUStealPercent = 0
	sample.Running = 0
	sample.Blocked = 0

	data, err := collector.read("/proc/stat")
	if err != nil {
		sample.Unavailable = append(sample.Unavailable, "cpu")

		return
	}

	for line := range strings.SplitSeq(data, "\n") {
		key, rest, _ := strings.Cut(line, " ")

		switch key {
		case "procs_running":
			sample.Running, _ = strconv.ParseUint(strings.TrimSpace(rest), 10, 64)
		case "procs_blocked":
			sample.Blocked, _ = strconv.ParseUint(strings.TrimSpace(rest), 10, 64)
		case "cpu":
			var (
				current [8]uint64
				delta   [8]uint64
				total   uint64
			)

			index := 0

			for field := range strings.FieldsSeq(rest) {
				if index == len(current) {
					break
				}

				current[index], _ = strconv.ParseUint(field, 10, 64)
				delta[index] = counterDelta(current[index], collector.cpu[index])
				total += delta[index]
				index++
			}

			if collector.cpu[0] != 0 && total != 0 {
				sample.CPUBusyPercent = 100 * float64(total-delta[3]-delta[4]-delta[7]) / float64(total)
				sample.CPUWaitPercent = 100 * float64(delta[4]) / float64(total)
				sample.CPUStealPercent = 100 * float64(delta[7]) / float64(total)
			}

			collector.cpu = current
		}
	}
}

func (collector *healthCollector) pressureSample() {
	clear(collector.sample.Pressure)
	resources := [...]string{"cpu", "memory", "io"}

	for _, resource := range resources {
		data, err := collector.read("/proc/pressure/" + resource)
		if err != nil {
			collector.sample.Unavailable = append(collector.sample.Unavailable, "pressure/"+resource)

			continue
		}

		for line := range strings.SplitSeq(data, "\n") {
			kind, rest, found := strings.Cut(line, " ")
			if !found {
				continue
			}

			var pressure health.Pressure

			for field := range strings.FieldsSeq(rest) {
				key, value, _ := strings.Cut(field, "=")

				switch key {
				case "avg10":
					pressure.Avg10, _ = strconv.ParseFloat(value, 64)
				case "total":
					pressure.Total, _ = strconv.ParseUint(value, 10, 64)
				}
			}

			collector.sample.Pressure[resource+"_"+kind] = pressure
		}
	}
}

func (collector *healthCollector) processes() {
	sample := &collector.sample
	sample.TopMemory = sample.TopMemory[:0]
	sample.TopCPU = sample.TopCPU[:0]
	sample.Processes = 0
	sample.ProcessesTruncated = false

	clear(collector.current)

	directory, err := os.Open("/proc")
	if err != nil {
		sample.Unavailable = append(sample.Unavailable, "processes")

		return
	}

	defer directory.Close()

	visited := 0

	for {
		names, readErr := directory.Readdirnames(128)

		for _, name := range names {
			pid, parseErr := strconv.Atoi(name)
			if parseErr != nil || pid <= 0 {
				continue
			}

			if visited == healthProcessLimit {
				sample.ProcessesTruncated = true

				break
			}

			visited++

			data, statErr := collector.read("/proc/" + name + "/stat")
			if statErr != nil {
				continue // Processes can exit while /proc is being sampled.
			}

			process, ticks, ok := parseHealthProcess(pid, data)
			if !ok {
				continue
			}

			sample.Processes++

			// A recycled PID must not inherit the previous process's CPU baseline.
			previous, exists := collector.previous[pid]
			if exists && previous.start == process.StartTicks {
				process.CPUTicks = counterDelta(ticks, previous.ticks)
			}

			collector.current[pid] = processCPU{start: process.StartTicks, ticks: ticks}

			sample.TopMemory = insertHealthProcess(sample.TopMemory, process, false)
			sample.TopCPU = insertHealthProcess(sample.TopCPU, process, true)
		}

		if readErr != nil || sample.ProcessesTruncated {
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				sample.Unavailable = append(sample.Unavailable, "processes")
			}

			break
		}
	}

	// Retain the two bounded maps across samples instead of rebuilding them.
	collector.previous, collector.current = collector.current, collector.previous
}

func parseHealthProcess(pid int, data string) (health.Process, uint64, bool) {
	start := strings.IndexByte(data, '(')
	end := strings.LastIndexByte(data, ')')

	if start < 0 || end <= start {
		return health.Process{}, 0, false
	}

	process := health.Process{PID: pid, Name: data[start+1 : end]}

	var ticks uint64

	field := 3

	for value := range strings.FieldsSeq(data[end+1:]) {
		switch field {
		case 3:
			process.State = value
		case 4:
			process.Parent, _ = strconv.Atoi(value)
		case 14, 15:
			count, _ := strconv.ParseUint(value, 10, 64)
			ticks += count
		case 22:
			process.StartTicks, _ = strconv.ParseUint(value, 10, 64)
		case 24:
			pages, _ := strconv.ParseUint(value, 10, 64)
			process.RSSKiB = pages * uint64(os.Getpagesize()/1024)

			return process, ticks, true
		}

		field++
	}

	return health.Process{}, 0, false
}

func insertHealthProcess(top []health.Process, process health.Process, cpu bool) []health.Process {
	value := process.RSSKiB

	if cpu {
		value = process.CPUTicks
	}

	if value == 0 {
		return top
	}

	index := 0

	for index < len(top) {
		other := top[index].RSSKiB

		if cpu {
			other = top[index].CPUTicks
		}

		if value > other {
			break
		}

		index++
	}

	if index >= cap(top) {
		return top
	}

	if len(top) < cap(top) {
		top = append(top, health.Process{})
	}

	copy(top[index+1:], top[index:len(top)-1])
	top[index] = process

	return top
}

func counterDelta(current, previous uint64) uint64 {
	if current < previous {
		return 0
	}

	return current - previous
}
