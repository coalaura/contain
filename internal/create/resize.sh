check_filesystem() {
	printf 'Checking offline disk %s with e2fsck -f -p\n' "$target_disk"
	status=0
	chroot /recovery /sbin/e2fsck -f -p "$target_disk" || status=$?
	printf 'e2fsck exited with status %d\n' "$status"
	case "$status" in
		0|1|2|3) ;;
		*) exit 1 ;;
	esac
}

test -x /recovery/sbin/resize2fs || test -x /recovery/usr/sbin/resize2fs
check_filesystem

printf 'Resizing offline disk %s to @SIZE_KIB@ KiB\n' "$target_disk"
chroot /recovery resize2fs "$target_disk" @SIZE_KIB@K

check_filesystem
status=0
