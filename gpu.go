package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/coalaura/contain/internal/guestgpu"
)

// This runs once before the guest broker starts. The image stays unchanged.
// A temporary VM uses its boot shell directly, without the session broker.
func (c *console) prepareGPU(ctx context.Context) error {
	var script strings.Builder

	script.WriteString("mv /run/initdc-setup/gpu.tar.gz /run/initdc-gpu.tar.gz" +
		" && { test -c /dev/dri/renderD128 || modprobe virtio_gpu || test -d /sys/module/virtio_gpu; }" +
		" && { for i in {1..100}; do test -c /dev/dri/renderD128 && break; sleep 0.1; done; test -c /dev/dri/renderD128; }")

	if imageOwner == nil {
		script.WriteString(" && mkdir /run/gpu && tar -xzf /run/initdc-gpu.tar.gz -C /run/gpu")
		script.WriteString(" && export LD_LIBRARY_PATH=/run/gpu/loader${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH} PATH=/run/gpu/bin:$PATH")

		for _, setting := range guestgpu.Settings() {
			script.WriteByte(' ')
			script.WriteString(shellQuote(setting))
		}
	}

	_, err := c.runShellOutputTimeout(ctx, script.String(), 30*time.Second)
	if err != nil {
		return fmt.Errorf("check guest virtio_gpu support and /dev/dri/renderD128: %w", err)
	}

	return nil
}
