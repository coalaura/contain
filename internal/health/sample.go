package health

import "time"

const (
	Interval = 10 * time.Second
	MaxFrame = 32 * 1024
)

type Sample struct {
	UptimeSeconds      float64             `json:"uptime_seconds"`
	IntervalSeconds    float64             `json:"interval_seconds"`
	CPUBusyPercent     float64             `json:"cpu_busy_percent"`
	CPUWaitPercent     float64             `json:"cpu_iowait_percent"`
	CPUStealPercent    float64             `json:"cpu_steal_percent"`
	Load1              float64             `json:"load1"`
	Running            uint64              `json:"running"`
	Blocked            uint64              `json:"blocked"`
	MemoryKiB          map[string]uint64   `json:"memory_kib"`
	VMEvents           map[string]uint64   `json:"vm_events_total"`
	Pressure           map[string]Pressure `json:"pressure"`
	TopMemory          []Process           `json:"top_memory"`
	TopCPU             []Process           `json:"top_cpu"`
	Processes          int                 `json:"processes_sampled"`
	ProcessesTruncated bool                `json:"processes_truncated"`
	Unavailable        []string            `json:"unavailable,omitempty"`
}

type Pressure struct {
	Avg10 float64 `json:"avg10_percent"`
	Total uint64  `json:"total_us"`
}

type Process struct {
	PID        int    `json:"pid"`
	Parent     int    `json:"ppid"`
	Name       string `json:"name"`
	State      string `json:"state"`
	RSSKiB     uint64 `json:"rss_kib"`
	CPUTicks   uint64 `json:"cpu_ticks_delta"`
	StartTicks uint64 `json:"start_ticks"`
}
