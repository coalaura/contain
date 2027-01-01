package desktop

import (
	"fmt"
	"os"
	"time"
)

// The reader publishes counters with the framebuffer under client.mutex.
// Only the UI thread writes diagnostics. Never log pixels or input contents.
type frameStats struct {
	updates, copies, rawBytes, copiedBytes int64
	decode                                 time.Duration
	latest                                 time.Time
}

type viewerStats struct {
	start             time.Time
	frames, samples   int
	wait, draw, worst time.Duration
}

func (s *viewerStats) presented(c *client, backend string, start, published time.Time) string {
	now := time.Now()

	s.frames++
	s.draw += now.Sub(start)

	if !published.IsZero() {
		s.samples++

		age := start.Sub(published)
		s.wait += age
		s.worst = max(s.worst, age)
	}

	if now.Sub(s.start) < time.Second {
		return ""
	}

	c.mutex.Lock()
	f := c.stats
	c.stats = frameStats{latest: f.latest}
	c.mutex.Unlock()

	seconds := now.Sub(s.start).Seconds()
	ms := float64(time.Millisecond)
	perFrame := ms * float64(s.frames)

	fmt.Fprintf(
		os.Stderr, "gui %s: %.1f updates/s, %.1f presents/s, raw %.1f MiB/s, CopyRect %d (%.1f MiB/s), receive+decode %.2f ms, ready-to-draw %.2f ms (max %.2f), draw+present %.2f ms\n",
		backend, float64(f.updates)/seconds, float64(s.frames)/seconds,
		float64(f.rawBytes)/(1<<20)/seconds, f.copies, float64(f.copiedBytes)/(1<<20)/seconds,
		float64(f.decode)/ms/float64(max(1, f.updates)), float64(s.wait)/ms/float64(max(1, s.samples)), float64(s.worst)/ms, float64(s.draw)/perFrame,
	)

	title := fmt.Sprintf(
		"contain | %s | %.0f updates/s | %.0f presents/s | %.1f MiB/s raw | %.0f CopyRect/s | %.2f ms draw",
		backend, float64(f.updates)/seconds, float64(s.frames)/seconds, float64(f.rawBytes)/(1<<20)/seconds,
		float64(f.copies)/seconds, float64(s.draw)/perFrame,
	)

	*s = viewerStats{start: now}

	return title
}
