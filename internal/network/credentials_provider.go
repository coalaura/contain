package network

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
)

const errOAuthEndpoint = oauthFailure("OpenAI OAuth requires a supported ChatGPT Codex Responses endpoint")

type providerDefinition struct {
	host        string
	environment string
	header      string
}

type networkProvider struct {
	name     string
	host     string
	header   string
	basePath string
	generic  bool
	key      string
	oauth    *oauthCredential
	codex    bool
}

var errCredentialEndpoint = errors.New("host API credentials only authorize approved provider endpoints")

var networkProviders = map[string]providerDefinition{
	"openai":     {host: "api.openai.com", environment: "OPENAI_API_KEY", header: "Authorization"},
	"openrouter": {host: "openrouter.ai", environment: "OPENROUTER_API_KEY", header: "Authorization"},
	"anthropic":  {host: "api.anthropic.com", environment: "ANTHROPIC_API_KEY", header: "X-Api-Key"},
	"groq":       {host: "api.groq.com", environment: "GROQ_API_KEY", header: "Authorization"},
	"mistral":    {host: "api.mistral.ai", environment: "MISTRAL_API_KEY", header: "Authorization"},
	"deepseek":   {host: "api.deepseek.com", environment: "DEEPSEEK_API_KEY", header: "Authorization"},
}

func (credentials *Credentials) intercepts(hostname []byte) bool {
	if credentials == nil || len(hostname) == 0 {
		return false
	}

	for index := range credentials.providers {
		provider := &credentials.providers[index]
		if bytes.EqualFold(hostname, []byte(provider.host)) || provider.codex && bytes.EqualFold(hostname, []byte("chatgpt.com")) {
			return true
		}
	}

	return false
}

func (credentials *Credentials) inject(request *http.Request, identity string, gateway *Gateway) error {
	if credentials == nil {
		return nil
	}

	var (
		selected *networkProvider
		denied   error
	)

	for index := range credentials.providers {
		provider := &credentials.providers[index]
		if provider.codex {
			// Leave unrelated ChatGPT traffic alone, but never send Codex tokens to the API host.
			if identity != provider.host && (identity != "chatgpt.com" || !strings.HasPrefix(request.URL.Path, "/backend-api/codex/")) {
				continue
			}

			if identity != "chatgpt.com" || !provider.permits(request) {
				return errOAuthEndpoint
			}
		} else if identity != provider.host {
			continue
		} else if !provider.permits(request) {
			if provider.oauth != nil {
				return errCredentialEndpoint
			}

			denied = errCredentialEndpoint

			continue
		}

		// Resolve ambiguity before touching an authorization header or refreshing a token.
		if selected != nil {
			return errCredentialEndpoint
		}

		selected = provider
	}

	if selected == nil {
		return denied
	}

	return selected.inject(request, gateway)
}

func (provider *networkProvider) permits(request *http.Request) bool {
	if request.URL.RawPath != "" {
		return false
	}

	endpoint := request.URL.Path

	if provider.oauth != nil {
		if provider.codex {
			return request.Method == http.MethodPost && (endpoint == "/backend-api/codex/responses" || endpoint == "/backend-api/codex/responses/compact")
		}

		return request.Method == http.MethodPost && endpoint == "/v1/responses" || request.Method == http.MethodGet && endpoint == "/v1/models"
	}

	if !provider.generic {
		return apiCredentialDestination(provider.name, request)
	}

	if request.URL.EscapedPath() != endpoint || !canonicalCredentialPath(endpoint) {
		return false
	}

	suffix, matches := strings.CutPrefix(endpoint, provider.basePath)
	return matches && (suffix == "" || suffix[0] == '/')
}

func (provider *networkProvider) inject(request *http.Request, gateway *Gateway) error {
	if provider.oauth == nil {
		// Anthropic clients can send X-Api-Key even on OpenRouter's Bearer endpoint.
		if provider.header == "X-Api-Key" {
			request.Header.Del("Authorization")
		} else if !provider.generic {
			request.Header.Del("X-Api-Key")
		}

		request.Header.Set(provider.header, provider.key)

		return nil
	}

	auth, err := provider.oauth.authorization(request.Context(), provider.name, gateway)
	if err != nil {
		return err
	}

	request.Header.Del("X-Api-Key")
	request.Header.Set("Authorization", "Bearer "+auth.Access)
	request.Header.Del("ChatGPT-Account-Id")

	if provider.codex && auth.AccountID != "" {
		request.Header.Set("ChatGPT-Account-Id", auth.AccountID)
	}

	return nil
}

func authorizeProvider(name string, auth networkAuth, baseURL string, store *oauthStore) (networkProvider, error) {
	definition, builtin := networkProviders[name]
	provider := networkProvider{name: name, host: definition.host, header: definition.header}

	switch auth.Type {
	case "oauth":
		if name != "openai" {
			return networkProvider{}, fmt.Errorf("OpenCode provider %q: OAuth is unsupported; an API key is required", name)
		}

		if !validOAuthAuth(auth) {
			return networkProvider{}, errors.New("invalid OpenAI OAuth credentials; log in again on the host")
		}

		journal, err := store.rotations()
		if err != nil {
			return networkProvider{}, err
		}

		rotation, _, err := store.resolveOAuth(auth, journal.Logins)
		if err != nil {
			return networkProvider{}, err
		}

		// Pin the account now, but recheck the host login under the rotation lock before first use.
		provider.oauth = &oauthCredential{
			identity: rotation.identity(),
			auth:     networkAuth{AccountID: rotation.Auth.AccountID},
			store:    store,
			gate:     make(chan struct{}, 1),
		}

		provider.codex = store.accounts[name].clientID == ""
	case "api":
		if !validCredentialToken(auth.Key) {
			return networkProvider{}, fmt.Errorf("provider %q: invalid API key", name)
		}

		if !builtin {
			var err error

			provider, err = genericNetworkProvider(name, baseURL)
			if err != nil {
				return networkProvider{}, err
			}
		}

		provider.key = auth.Key
		if provider.header == "Authorization" {
			provider.key = "Bearer " + auth.Key
		}
	default:
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: unsupported credential type", name)
	}

	return provider, nil
}

func apiCredentialDestination(name string, request *http.Request) bool {
	endpoint := request.URL.Path

	switch request.Method {
	case http.MethodGet:
		switch name {
		case "openai", "anthropic", "mistral":
			return endpoint == "/v1/models"
		case "openrouter":
			return endpoint == "/api/v1/models" || endpoint == "/api/v1/models/user"
		case "groq":
			return endpoint == "/openai/v1/models"
		case "deepseek":
			return endpoint == "/models" || endpoint == "/v1/models"
		}
	case http.MethodPost:
		switch name {
		case "openai":
			return endpoint == "/v1/chat/completions" || endpoint == "/v1/responses" || endpoint == "/v1/responses/compact"
		case "openrouter":
			return endpoint == "/api/v1/chat/completions" || endpoint == "/api/v1/responses" || endpoint == "/api/v1/messages"
		case "anthropic":
			return endpoint == "/v1/messages" || endpoint == "/v1/messages/count_tokens"
		case "groq":
			return endpoint == "/openai/v1/chat/completions"
		case "mistral":
			return endpoint == "/v1/chat/completions" || endpoint == "/v1/fim/completions"
		case "deepseek":
			return endpoint == "/chat/completions" || endpoint == "/v1/chat/completions"
		}
	}

	return false
}

func genericNetworkProvider(name, baseURL string) (networkProvider, error) {
	if baseURL == "" {
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: configure settings.baseURL in host opencode.json or opencode.jsonc", name)
	}

	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: invalid baseURL", name)
	}

	host, validHost := networkDomain(endpoint.Hostname())
	validPort := endpoint.Port() == "" || endpoint.Port() == "443"
	validURL := endpoint.Scheme == "https" && endpoint.User == nil && endpoint.RawQuery == "" && !endpoint.ForceQuery && endpoint.Fragment == "" && !strings.Contains(baseURL, "#")
	validPath := endpoint.RawPath == "" && endpoint.EscapedPath() == endpoint.Path && canonicalCredentialPath(endpoint.Path)

	if !validHost || !validPort || !validURL || !validPath || strings.HasSuffix(endpoint.Host, ":") || strings.HasSuffix(endpoint.Hostname(), ".") {
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: baseURL must be an HTTPS domain URL on port 443 with a canonical path and no user info, query or fragment", name)
	}

	return networkProvider{
		name:     name,
		host:     host,
		header:   "Authorization",
		basePath: strings.TrimSuffix(endpoint.Path, "/"),
		generic:  true,
	}, nil
}

func canonicalCredentialPath(value string) bool {
	if value == "" || value == "/" {
		return true
	}

	// Reject aliases that an upstream server could normalize outside the configured base path.
	if !strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\%;\r\n\x00") {
		return false
	}

	return path.Clean(value) == strings.TrimSuffix(value, "/")
}
