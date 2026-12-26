# Sourced once by the login shell, before starting the broker or temporary command.
# Only built-in API key variable names follow the synthetic token.
if type -P opencode >/dev/null; then
	if ! /run/contain-resize --opencode-timeout </run/contain-guest/auth-import.json; then
		printf '%s\n' 'Guest OpenCode credential import failed; continuing without reconciliation.' >&2
	fi

	export OPENCODE_AUTH_CONTENT="$(</run/contain-guest/auth.json)"
	if [[ -f /run/contain-guest/config.json ]]; then
		export OPENCODE_CONFIG_CONTENT="$(</run/contain-guest/config.json)"
	fi
fi

__contain_codex_login() (
	# CODEX_API_KEY only covers non-interactive commands. Seed the file login
	# without replacing a guest account, a symlink or an existing config.
	directory=${CODEX_HOME:-$HOME/.codex}
	if [[ -e $directory/auth.json || -L $directory/auth.json ]]; then
		return 0
	fi

	umask 077
	set -C
	mkdir -p -- "$directory" && printf '{"auth_mode":"apikey","OPENAI_API_KEY":"%s"}\n' "$1" >"$directory/auth.json"
)

__contain_api_keys() {
	local variable pi=false
	if type -P pi >/dev/null; then
		pi=true
	fi

	for variable in "${@:2}"; do
		if [[ $variable == OPENAI_API_KEY ]] && type -P codex >/dev/null; then
			__contain_codex_login "$1" || printf '%s\n' 'Guest Codex credential setup failed.' >&2
			export CODEX_CA_CERTIFICATE="${CODEX_CA_CERTIFICATE:-/usr/local/share/ca-certificates/contain.crt}"
		fi

		if [[ -v $variable ]]; then
			continue
		fi

		if [[ $pi == true ]] || { [[ $variable == ANTHROPIC_API_KEY ]] && type -P claude >/dev/null; }; then
			export "$variable=$1"
		fi
	done
}

__contain_api_keys "$@"
unset -f __contain_api_keys __contain_codex_login
