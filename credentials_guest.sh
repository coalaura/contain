# Sourced once by the login shell, before starting the broker or temporary command.
# Only built-in API key variable names follow the synthetic token.
__contain_opencode() {
	local content failed=0
	/run/contain-resize --opencode-timeout </run/contain-guest/auth-import.json || failed=1

	content=$(</run/contain-guest/auth.json) && export OPENCODE_AUTH_CONTENT="$content" || failed=1
	if [[ -f /run/contain-guest/config.json ]]; then
		content=$(</run/contain-guest/config.json) && export OPENCODE_CONFIG_CONTENT="$content" || failed=1
	fi

	return "$failed"
}

__contain_codex() {
	# CODEX_API_KEY only covers non-interactive commands.
	export CODEX_CA_CERTIFICATE="${CODEX_CA_CERTIFICATE:-/usr/local/share/ca-certificates/contain.crt}" || return 1
	/run/contain-resize --codex "${CODEX_HOME:-$HOME/.codex}"
}

__contain_api_keys() {
	local variable key pi=false failed=0
	if type -P pi >/dev/null; then
		pi=true
	fi

	for variable in "${@:2}"; do
		if [[ $variable == OPENAI_API_KEY ]] && type -P codex >/dev/null; then
			__contain_codex >/dev/null || printf '%s\n' 'CONTAIN_CREDENTIAL_ERROR:codex'
		fi

		if [[ -v $variable ]]; then
			continue
		fi

		if [[ $pi == true ]] || { [[ $variable == ANTHROPIC_API_KEY ]] && type -P claude >/dev/null; }; then
			key=$1
			# Pi treats OpenAI credentials without sk- as ChatGPT sign-ins.
			if [[ $variable == OPENAI_API_KEY ]]; then
				key=sk-$1
			fi

			export "$variable=$key" || failed=1
		fi
	done

	return "$failed"
}

# Only fixed failure markers may reach the startup console.
if type -P opencode >/dev/null; then
	__contain_opencode >/dev/null 2>&1 || printf '%s\n' 'CONTAIN_CREDENTIAL_ERROR:opencode'
fi

__contain_api_keys "$@" 2>/dev/null || printf '%s\n' 'CONTAIN_CREDENTIAL_ERROR:environment'
unset -f __contain_api_keys __contain_codex __contain_opencode
