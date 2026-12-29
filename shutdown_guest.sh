shutdown_guest() {
	local __initdc_exit_status=$?
	trap '' HUP INT TERM

	# Release the workspace before the host sees the marker and requests poweroff.
	cd /
	printf 'Shutting down...\n' >&2
	printf '\036%s%s_EXIT:%d\037' '@LEFT@' '@RIGHT@' "$__initdc_exit_status"

	# Keep the console open during shutdown. Fall back to local poweroff if
	# the control helper is unavailable.
	/bin/busybox sleep 10
	[ ! -f /run/initdc-poweroff ] || return
	: > /run/initdc-poweroff || :
	poweroff
}

trap shutdown_guest EXIT
trap 'exit 129' HUP
