set -e
trap 'printf "Guest network setup failed: %s\n" "$step" >&2' ERR

gateway_dns="nameserver $2"$'\noptions timeout:5 attempts:2'

if [[ $1 == closed ]]; then
	step='clear stale gateway DNS'
	if [[ -f /etc/resolv.conf && $(< /etc/resolv.conf) == "$gateway_dns" ]]; then
		: > /etc/resolv.conf
	fi

	exit 0
fi

step='check image tools'
command -v update-ca-certificates >/dev/null && command -v ip >/dev/null || {
	printf '%s\n' 'Image requires ca-certificates and an IPv6-capable ip command (BusyBox or iproute2).' >&2
	exit 1
}

step='check guest trust store'
source_ca=/run/initdc-setup/platform-trust-root.crt
installed_ca=/usr/local/share/ca-certificates/platform-trust-root.crt
bundle=/etc/ssl/certs/ca-certificates.crt
linked_ca=/etc/ssl/certs/ca-cert-platform-trust-root.pem
checksum=/etc/ssl/ca-bundle.sha256

trust_current() {
	[[ -s "$bundle" && -s "$checksum" && "$linked_ca" -ef "$installed_ca" ]] || return 1
	cmp -s "$source_ca" "$installed_ca" || return 1
	[[ $(sha256sum "$bundle") == "$(< "$checksum")" ]]
}

if ! trust_current; then
	step='install public CA'
	# A failed update must not leave the old bundle marked current for a new CA.
	rm -f "$checksum"
	mkdir -p /usr/local/share/ca-certificates
	cp "$source_ca" "$installed_ca"

	step='update guest trust store'
	update-ca-certificates
	sha256sum "$bundle" > "$checksum"
fi

step='configure guest DNS'
printf '%s\n' "$gateway_dns" > /etc/resolv.conf
