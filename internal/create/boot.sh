#!/bin/sh
set -eu

# Install before apk triggers the first mkinitfs build.
target=$1
mkdir -p "$target/etc/mkinitfs" "$target/etc/conf.d"
cat > "$target/etc/mkinitfs/mkinitfs.conf" <<'CONFIG'
features="base ext4 nvme virtio"
if command -v pigz >/dev/null; then
	complevel_gzip=-0
fi

# Keep Alpine's init in the archive and respect explicit mkinitfs -i overrides.
if [ "${init:-}" = /usr/share/mkinitfs/initramfs-init ]; then
	custom_files="${custom_files:-} $init"
	init=/etc/mkinitfs/contain-init
fi
CONFIG

cat > "$target/etc/mkinitfs/contain-init" <<'INIT'
#!/bin/sh

# Accelerate only the plain local root lookup. Alpine still probes the
# filesystem, mounts root and handles recovery and switch_root.
nlplug-findfs() {
	local disk= storage filesystem console
	if [ "$#" = 3 ] && [ "$1" = -p ] && [ "$2" = /sbin/mdev ]; then
		case "$3" in
			/dev/nvme0n1) disk=nvme ;;
			/dev/vda) disk=virtio_blk ;;
		esac
	fi

	if [ -n "$disk" ] && [ "${SINGLEMODE:-}" != yes ] && [ "${rootfstype:-ext4}" = ext4 ]; then
		modprobe -qb "$disk" &
		storage=$!
		modprobe -qb ext4 &
		filesystem=$!
		modprobe -qab virtio_pci virtio_console &
		console=$!
		modprobe -qb virtiofs
		wait "$console"
		wait "$storage"
		wait "$filesystem"

		if [ -b "$3" ] && [ -c /dev/hvc0 ] && grep -qw ext4 /proc/filesystems && grep -qw virtiofs /proc/filesystems; then
			return 0
		fi
	fi

	command nlplug-findfs "$@"
}

. /usr/share/mkinitfs/initramfs-init
INIT

# Overlap driver discovery with mdev's device node scan. Enable hotplug
# first so devices exposed by either scan get their normal mdev rules.
cat > "$target/etc/conf.d/mdev" <<'MDEV'
# Alpine's mdev coldplug walks the entire device tree looking for USB
# hubs. Only skip that particular search when there is no USB bus.
find() {
	if [ "$#" = 3 ] && [ "$1" = /sys/devices ] && [ "$2" = -name ] && [ "$3" = 'usb[0-9]*' ] && [ ! -d /sys/bus/usb ]; then
		return 0
	fi
	command find "$@"
}

contain_probe() (
	set -o pipefail
	# Use sysfs device indexes instead of descending through every attribute.
	for path in /sys/bus/*/devices/*/modalias /sys/class/*/*/modalias /sys/devices/system/*/modalias; do
		[ ! -f "$path" ] || printf '%s\0' "$path"
	done | xargs -0 -r sort -u | xargs -n 8 -P 4 sh -c '
		# Without -r, empty discovery runs this once with no aliases.
		[ "$#" -gt 0 ] || exit 1
		errors=$(LC_ALL=C modprobe -b -a "$@" 2>&1) && exit 0
		# Unmatched aliases and drivers declining a device (e.g. fjes)
		# are normal. Retry other failures through hwdrivers.
		[ "$?" = 1 ] && [ -n "$errors" ] || exit 1
		printf "%s\n" "$errors" | grep -Evq "^modprobe: (WARNING: Module .* not found in directory /lib/modules/.*|ERROR: could not insert .*: No such device)$" && exit 1
		[ "$?" = 1 ]
	' sh
)

start_pre() {
	get_bootparam noautodetect && return 0

	local rule='^\$MODALIAS=\.\*[[:space:]].*@modprobe .*"\$MODALIAS"$'
	grep -q "$rule" /etc/mdev.conf || return 0
	echo /sbin/mdev > /proc/sys/kernel/hotplug || return 0

	contain_probe &
	contain_drivers=$!
}

start_post() {
	if [ -z "${contain_drivers:-}" ] || ! wait "$contain_drivers"; then
		get_bootparam noautodetect && return 0
		rc-service -D hwdrivers start
		return $?
	fi

	if [ -e /dev/fb0 ] && [ ! -e /sys/module/fbcon ]; then
		modprobe -b -q fbcon
	fi
	return 0
}
MDEV
