set -eu
umask 077

cleanup() {
	[ -z "$temporary" ] || rm -rf -- "$temporary"
	if [ "$mounted" = yes ]; then
		umount "$staging" || return
	fi
	rmdir "$staging"
}

check_destination() {
	ancestor=$parent
	while [ "$ancestor" != / ]; do
		if [ -L "$ancestor" ]; then
			printf 'snapshot parent is a symlink: %s\n' "$ancestor" >&2
			return 1
		fi
		ancestor=${ancestor%/*}
		[ -n "$ancestor" ] || ancestor=/
	done

	while IFS=' ' read -r mount_id parent_id device root mounted_path rest; do
		case "$mounted_path" in
			*'\'*)
				mounted_path=$(printf '%b/' "$mounted_path")
				mounted_path=${mounted_path%/}
				;;
		esac
		case "$mounted_path" in
			"$target"|"$target"/*)
				printf 'snapshot destination contains a mount: %s\n' "$mounted_path" >&2
				return 1
				;;
		esac
		case "$rest" in
			*' - virtiofs '*|*' - fuse '*)
				case "$target" in
					"$mounted_path"/*)
						printf 'snapshot destination is inside a host mount: %s\n' "$mounted_path" >&2
						return 1
						;;
				esac
				;;
		esac
	done < /proc/self/mountinfo
}

staging=$(mktemp -d /run/contain-snapshots.XXXXXX)
mounted=no
temporary=
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
mount -t virtiofs -o ro contain_snapshots "$staging"
mounted=yes
index=0

while [ "$#" -gt 0 ]; do
	kind=$1
	target=$2
	shift 2
	parent=${target%/*}
	[ -n "$parent" ] || parent=/
	check_destination
	mkdir -p -- "$parent"
	if [ "$kind" = directory ]; then
		temporary=$(mktemp -d "$parent/.contain-snapshot.XXXXXX")
		tar -xf "$staging/$index" -C "$temporary" --no-same-owner --no-same-permissions
		# Extract successfully before removing the old tree; never merge stale guest files.
		rm -rf -- "$target"
	else
		# Replace the directory entry, rather than modifying a possibly hard-linked inode.
		temporary=$(mktemp "$parent/.contain-snapshot.XXXXXX")
		cat "$staging/$index" > "$temporary"
		chmod 600 "$temporary"
	fi
	mv -fT -- "$temporary" "$target"
	temporary=
	index=$((index + 1))
done

umount "$staging"
mounted=no
/run/contain-resize --session-detach contain_snapshots
