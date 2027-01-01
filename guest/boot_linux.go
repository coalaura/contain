package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	clockConfig   = "/etc/conf.d/hwclock"
	clockOverride = "/run/initdc-hwclock"
)

// Alpine moves /run and /sys to the guest root before switch_root. Keep
// BusyBox as PID 1 and leave its login and shutdown actions untouched.
func bootGuest() {
	if useKernelClock() {
		fmt.Fprintln(os.Stderr, "initdc: rtc kernel")
	} else {
		fmt.Fprintln(os.Stderr, "initdc: rtc default")
	}

	os.Args[0] = "/sbin/init"

	err := unix.Exec(os.Args[0], os.Args, os.Environ())
	if err != nil {
		panic(err)
	}
}

// A second --hctosys with util-linux waits for an RTC update interrupt.
// Only omit it when Linux already set the clock from rtc0 and OpenRC has
// the stock UTC configuration. Fall back to the image on any failure.
func useKernelClock() bool {
	synced, err := os.ReadFile("/sys/class/rtc/rtc0/hctosys")
	if err != nil || strings.TrimSpace(string(synced)) != "1" {
		return false
	}

	info, err := os.Lstat(clockConfig)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 {
		return false
	}

	_, err = os.Lstat(clockConfig + ".boot")
	if !os.IsNotExist(err) {
		return false
	}

	config, err := os.ReadFile(clockConfig)
	if err != nil || !stockClockConfig(string(config)) {
		return false
	}

	// OpenRC still runs --systz. Remove this bind mount after login so
	// edits, package upgrades and shutdown see the original file.
	config = append(config, '\n')
	config = append(config, `: "${clock_hctosys:=NO}"`+"\n"...)

	err = os.WriteFile(clockOverride, config, 0600)
	if err != nil {
		return false
	}

	return unix.Mount(clockOverride, clockConfig, "", unix.MS_BIND, "") == nil
}

func stockClockConfig(config string) bool {
	utc := false

	for line := range strings.SplitSeq(config, "\n") {
		line = strings.TrimSpace(line)

		switch {
		case line == "", strings.HasPrefix(line, "#"), line == `clock_args=""`:
		case line == `clock="UTC"`:
			utc = true
		default:
			return false
		}
	}

	return utc
}
