#!/bin/sh

wait_for() {
	local description="$1" uptime idle deadline
	shift
	read -r uptime idle < /proc/uptime
	deadline=$((${uptime%%.*} + 10))

	until "$@"; do
		read -r uptime idle < /proc/uptime
		if [ "${uptime%%.*}" -ge "$deadline" ]; then
			printf 'Timed out waiting for %s\n' "$description" >&2
			return 1
		fi

		sleep 0.05
	done
}

find_disk() {
	local block serial
	for block in /sys/block/vd*; do
		[ -r "$block/serial" ] || continue
		# Virtio serial attributes can omit the trailing newline.
		read -r serial < "$block/serial" || [ -n "$serial" ] || continue
		if [ "$serial" = contain-root ]; then
			target_disk="/dev/${block##*/}"
			[ -b "$target_disk" ] && return 0
		fi
	done

	return 1
}

# Keep PID 1 alive and distinguish bootstrap failures from e2fsck's exit code 1
# (successful repairs). Publish a result only after syncing the offline disk.
if [ "${1:-}" != repair ]; then
	/bin/sh "$0" repair
	setup_status=$?
	status=255
	if [ "$setup_status" -eq 0 ] && [ -r /run/contain-repair-status ]; then
		read -r status < /run/contain-repair-status
	fi

	/bin/busybox sync
	printf '\n@STATUS_MARKER@%d\n' "$status"
	/bin/busybox poweroff -f
	while :; do
		/bin/busybox sleep 1
	done
fi

set -eu

export PATH=/usr/sbin:/usr/bin:/sbin:/bin
/bin/busybox --install -s
mkdir -p /proc /sys /dev /run /tmp /recovery
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
chmod 1777 /tmp

# These early drivers are already in the netboot initramfs. No ext4 mount or
# image-provided boot files, services or configuration are used during repair.
modprobe -a virtio_pci virtio_blk virtio_net
target_disk=
wait_for 'repair disk' find_disk

wait_for 'recovery network' test -d /sys/class/net/eth0
ip link set lo up
ip link set eth0 up
timeout 15 udhcpc -i eth0 -s /usr/share/udhcpc/default.script -f -n -q -t 5 -T 1

# Install into a separate RAM root to avoid replacing the running initramfs's
# busybox or apk. Only the device tree and kernel views are shared with it.
mount -t tmpfs -o mode=0755 tmpfs /recovery
mkdir -p /recovery/etc/apk/keys /recovery/etc/ssl /recovery/dev /recovery/proc /recovery/sys /recovery/tmp
chmod 1777 /recovery/tmp
cp /etc/apk/keys/* /recovery/etc/apk/keys/
cp /etc/apk/repositories /recovery/etc/apk/repositories
cp /etc/resolv.conf /recovery/etc/resolv.conf
cp /etc/ssl/cert.pem /recovery/etc/ssl/cert.pem
mount --bind /dev /recovery/dev
mount --bind /proc /recovery/proc
mount --bind /sys /recovery/sys

apk --root /recovery --initdb --no-cache --no-scripts add e2fsprogs
test -x /recovery/sbin/e2fsck

while read -r device mountpoint rest; do
	if [ "$device" = "$target_disk" ]; then
		printf 'Refusing to repair mounted disk %s\n' "$target_disk" >&2
		exit 1
	fi
done < /proc/mounts

printf 'Checking offline disk %s with e2fsck -f @REPAIR_MODE@\n' "$target_disk"
status=0
chroot /recovery /sbin/e2fsck -f @REPAIR_MODE@ "$target_disk" || status=$?
printf 'e2fsck exited with status %d\n' "$status"
printf '%d\n' "$status" > /run/contain-repair-status
