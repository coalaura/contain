# Drop the boot-only OpenRC override before sessions can edit the image.
if [ /etc/conf.d/hwclock -ef /run/initdc-hwclock ]; then
    /bin/busybox umount /etc/conf.d/hwclock || exit 1
    rm -f /run/initdc-hwclock
fi

[ "$(readlink /proc/1/exe)" = /bin/busybox ] || exit 0
[ -f /etc/inittab ] && [ ! -L /etc/inittab ] || exit 0

# Only replace the stock Alpine action; preserve custom shutdown sequences.
actions=$(awk -F: '$3 == "shutdown" { print }' /etc/inittab) || exit 1
[ "$actions" = '::shutdown:/sbin/openrc shutdown' ] || exit 0

# Only accelerate power-off requests marked by initdc.
# Returning from this action leaves BusyBox's normal shutdown fallback intact.
sed -i "s|^::shutdown:/sbin/openrc shutdown$|::shutdown:/bin/sh -c '/sbin/openrc shutdown \&\& [ -f /run/initdc-poweroff ] \&\& /bin/mount -o remount,ro / \&\& /bin/busybox poweroff -f'|" /etc/inittab || exit 1
kill -HUP 1
