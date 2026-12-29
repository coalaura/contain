set -euo pipefail
umask 077

cleanup() {
	[ -z "$temporary" ] || rm -rf -- "$temporary"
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

temporary=
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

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
		/run/initdc --receive | tar -xf - -C "$temporary" --no-same-owner --no-same-permissions
		# After an exchange the previous tree is at the temporary path.
		/run/initdc --replace-directory "$temporary" "$target"
		cleanup
	else
		# Replace the directory entry, rather than modifying a possibly hard-linked inode.
		temporary=$(mktemp "$parent/.contain-snapshot.XXXXXX")
		/run/initdc --receive > "$temporary"
		chmod 600 "$temporary"
		mv -fT -- "$temporary" "$target"
	fi
	temporary=
done
