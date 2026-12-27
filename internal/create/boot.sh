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
	local disk= storage filesystem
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
		modprobe -qab virtio_pci virtio_console virtiofs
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

# Run one complete coldplug scan. mdev is already listening for devices
# exposed by these drivers, so hwdrivers' second scan is redundant.
cat > "$target/etc/conf.d/mdev" <<'MDEV'
start_post() {
	get_bootparam noautodetect && return 0

	local rule='^\$MODALIAS=\.\*[[:space:]].*@modprobe .*"\$MODALIAS"$'
	if [ "$(cat /proc/sys/kernel/hotplug)" != /sbin/mdev ] || ! grep -q "$rule" /etc/mdev.conf; then
		rc-service -D hwdrivers start
		return $?
	fi

	find /sys/devices -name modalias -type f -print0 | xargs -0 sort -u | xargs modprobe -b -a 2>/dev/null
	if [ -e /dev/fb0 ] && [ ! -e /sys/module/fbcon ]; then
		modprobe -b -q fbcon
	fi
	return 0
}
MDEV
