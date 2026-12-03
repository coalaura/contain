printf 'Checking offline disk %s with e2fsck -f @REPAIR_MODE@\n' "$target_disk"
status=0
chroot /recovery /sbin/e2fsck -f @REPAIR_MODE@ "$target_disk" || status=$?
printf 'e2fsck exited with status %d\n' "$status"
