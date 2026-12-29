#!/bin/sh
set -eu

export HOME=/root
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

tools=@TOOLS@
agents='@AGENTS@'

fail() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

selected() {
	case " $agents " in
		*" $1 "*) return 0 ;;
		*) return 1 ;;
	esac
}

download() {
	curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 30 -o "$1" "$2" || fail "could not download $2"
}

temporary=$(mktemp -d)
trap 'rm -rf "$temporary"' 0
trap 'exit 130' INT
trap 'exit 143' TERM

set --
if "$tools"; then
	set -- python3 py3-pip py3-virtualenv py3-setuptools rust cargo lld gcc g++ cmake openssh sudo tzdata coreutils findutils grep sed gawk diffutils patch file which less tree jq wget openssl gnupg tar gzip bzip2 xz zstd zip unzip lsof iputils bind-tools build-base linux-headers pkgconf perl shellcheck shfmt
	set -- "$@" procps-ng util-linux pciutils strace
fi

if "$tools" || selected opencode; then
	set -- "$@" curl git libstdc++
elif selected codex; then
	set -- "$@" curl
fi

if selected claude; then
	printf '\nAdding the Claude Code stable APK repository...\n'
	key=/etc/apk/keys/claude-code.rsa.pub
	wget -O "$key" https://downloads.claude.ai/keys/claude-code.rsa.pub
	checksum=395759c1f7449ef4cdef305a42e820f3c766d6090d142634ebdb049f113168b6
	printf '%s  %s\n' "$checksum" "$key" | sha256sum -c - || fail "Claude Code signing key mismatch; check Anthropic's published APK key"
	printf '@claude https://downloads.claude.ai/claude-code/apk/stable\n' >> /etc/apk/repositories
	set -- "$@" claude-code@claude
fi

if "$tools" || selected pi; then
	set -- "$@" fd ripgrep
fi

if selected pi; then
	set -- "$@" nodejs npm
fi

printf '\nInstalling Alpine packages...\n'
apk add --no-cache "$@"

set --
if "$tools"; then
	git config --system core.autocrlf input
	git config --system core.untrackedCache true
	git config --system diff.renames true
	git config --system merge.conflictStyle zdiff3
	git config --system push.autoSetupRemote true
	git config --system fetch.prune true
	git config --system branch.sort -authordate

	mkdir -p "$HOME" /etc/profile.d
	cat > /etc/profile.d/contain-tools.sh <<'PROFILE'
export PATH="/usr/local/go/bin:/usr/local/zig:$HOME/.bun/bin:$PATH"
PROFILE
	. /etc/profile.d/contain-tools.sh
	set -- go pace zig bun:musl builder vet ffwebp:full
fi

if selected opencode; then
	set -- "$@" opencode:musl
fi

if [ "$#" -gt 0 ]; then
	printf '\nInstalling Tap and packages: %s\n' "$*"
	download "$temporary/install-tap.sh" https://src.ws2.sh/tap/install.sh
	sh "$temporary/install-tap.sh" || fail "could not install Tap for $*"
	tap get "$@" || fail "Tap could not install or verify: $*"
fi

if "$tools"; then
	ln -sf bun "$HOME/.bun/bin/bunx"
	ln -sf /usr/bin/lld /usr/bin/rust-lld

	printf '\nVerifying toolchains...\n'
	for command_name in tap go gofmt pace bun bunx zig builder vet ffwebp rustc cargo lld rust-lld rg ps lscpu lsblk findmnt lspci strace; do
		command -v "$command_name" >/dev/null 2>&1 || fail "expected command is missing after provisioning: $command_name"
	done

	tap --version
	go version
	pace version
	bun --version
	zig version
	python3 --version
	rustc --version
	cargo --version
	rust-lld -flavor gnu --version
fi

if selected codex; then
	printf '\nInstalling Codex CLI...\n'
	download "$temporary/install-codex.sh" https://chatgpt.com/codex/install.sh
	if ! CODEX_NON_INTERACTIVE=1 CODEX_INSTALL_DIR=/usr/local/bin sh "$temporary/install-codex.sh"; then
		fail "Codex CLI installation failed; see the installer output above"
	fi
fi

if selected pi; then
	printf '\nInstalling Pi...\n'
	if ! npm install --global --ignore-scripts --no-audit --no-fund --cache "$temporary/npm" @earendil-works/pi-coding-agent@latest; then
		fail "Pi installation failed; see the npm output above"
	fi
fi

for agent in $agents; do
	printf '\nVerifying %s...\n' "$agent"
	bash -lc '"$1" --version' bash "$agent" || fail "$agent failed to start on the guest login PATH"
done
