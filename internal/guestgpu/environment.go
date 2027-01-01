// Package guestgpu describes the bundled guest graphics runtime.
package guestgpu

const Manifest = "/run/gpu/gfxstream.json"

// Settings are shared by persistent session init and the temporary boot shell.
// Xvnc has no DRI3 buffer import path. Mesa copies the rendered Vulkan image
// into a host-visible buffer and submits it over X11 without MIT-SHM.
func Settings() []string {
	return []string{
		"VK_DRIVER_FILES=" + Manifest,
		"MESA_VK_WSI_DEBUG=sw,noshm",
		"MESA_LOADER_DRIVER_OVERRIDE=zink",
		"LIBGL_KOPPER_DRI2=true",
		"LIBGL_DRIVERS_PATH=/run/gpu/dri",
	}
}
