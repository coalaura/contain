set -e
trap 'printf "Guest network setup failed: %s\n" "$step" >&2' ERR

gateway_dns=$'nameserver 192.0.2.1\noptions timeout:5 attempts:2'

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
source_ca=/run/contain-guest/contain.crt
installed_ca=/usr/local/share/ca-certificates/contain.crt
bundle=/etc/ssl/certs/ca-certificates.crt
linked_ca=/etc/ssl/certs/ca-cert-contain.pem

trust_current() {
	[[ -s "$bundle" && "$linked_ca" -ef "$installed_ca" ]] || return 1
	cmp -s "$source_ca" "$installed_ca" || return 1

	# A failed update can leave the new source in place but the old bundle.
	local certificate
	certificate=$(< "$source_ca") || return 1
	[[ $'\n'$(< "$bundle")$'\n' == *$'\n'"$certificate"$'\n'* ]]
}

if ! trust_current; then
	step='install public CA'
	mkdir -p /usr/local/share/ca-certificates
	cp "$source_ca" "$installed_ca"

	step='update guest trust store'
	update-ca-certificates
fi

step='configure guest DNS'
printf '%s\n' "$gateway_dns" > /etc/resolv.conf
