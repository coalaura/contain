package network

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/coalaura/contain/internal/opencode"
)

type networkProvider struct {
	name     string
	host     string
	header   string
	bearer   bool
	basePath string
	generic  bool
}

type networkAuth struct {
	Type      string `json:"type"`
	Key       string `json:"key,omitempty"`
	Access    string `json:"access,omitempty"`
	Refresh   string `json:"refresh,omitempty"`
	Expires   int64  `json:"expires,omitempty"`
	AccountID string `json:"accountId,omitempty"`
}

type Credentials struct {
	keys          map[string]string
	providers     []networkProvider
	placeholder   string
	imports       []byte
	oauth         map[string]*oauthCredential
	store         *oauthStore
	configuration string
}

type credentialGuestConfiguration struct {
	Provider map[string]credentialGuestProvider `json:"provider"`
}

type credentialGuestProvider struct {
	Options credentialGuestOptions `json:"options"`
}

type credentialGuestOptions struct {
	BaseURL   string `json:"baseURL,omitempty"`
	Transport string `json:"transport,omitempty"`
}

var errCredentialEndpoint = errors.New("host API credentials only authorize approved provider endpoints")

var networkProviders = []networkProvider{
	{name: "openai", host: "api.openai.com", header: "Authorization", bearer: true},
	{name: "openrouter", host: "openrouter.ai", header: "Authorization", bearer: true},
	{name: "anthropic", host: "api.anthropic.com", header: "X-Api-Key"},
	{name: "groq", host: "api.groq.com", header: "Authorization", bearer: true},
	{name: "mistral", host: "api.mistral.ai", header: "Authorization", bearer: true},
	{name: "deepseek", host: "api.deepseek.com", header: "Authorization", bearer: true},
}

func (credentials *Credentials) Placeholder() string {
	return credentials.placeholder
}

func (credentials *Credentials) Imports() []byte {
	return credentials.imports
}

func (credentials *Credentials) Configuration() string {
	return credentials.configuration
}

func (credentials *Credentials) intercepts(hostname []byte) bool {
	if credentials == nil || len(hostname) == 0 {
		return false
	}

	for index := range credentials.providers {
		provider := &credentials.providers[index]
		configured := credentials.keys[provider.name] != "" || credentials.oauth[provider.name] != nil

		if configured && bytes.EqualFold(hostname, []byte(provider.host)) {
			return true
		}
	}

	return credentials.oauth["openai"] != nil && !credentials.tokenSharing() && bytes.EqualFold(hostname, []byte("chatgpt.com"))
}

func (credentials *Credentials) tokenSharing() bool {
	return credentials.store != nil && credentials.store.accounts["openai"].clientID != ""
}

func (credentials *Credentials) inject(request *http.Request, identity string, gateway *Gateway) error {
	if credentials == nil {
		return nil
	}

	for name, credential := range credentials.oauth {
		direct := name == "openai" && credentials.tokenSharing()

		if !oauthDestination(name, identity, request, direct) {
			if direct && identity == "api.openai.com" {
				return errCredentialEndpoint
			}

			if name == "openai" && !direct && (identity == "api.openai.com" || identity == "chatgpt.com" && strings.HasPrefix(request.URL.Path, "/backend-api/codex/")) {
				return oauthFailure("OpenAI OAuth requires a supported ChatGPT Codex Responses endpoint")
			}

			if name == "anthropic" && identity == "api.anthropic.com" {
				return oauthFailure("Anthropic OAuth supports POST /v1/messages and /v1/messages/count_tokens only")
			}

			continue
		}

		auth, err := credential.authorization(request.Context(), credentials.store, name, gateway)
		if err != nil {
			return err
		}

		request.Header.Del("X-Api-Key")
		request.Header.Set("Authorization", "Bearer "+auth.Access)

		if name == "openai" {
			request.Header.Del("ChatGPT-Account-Id")

			if !direct && auth.AccountID != "" {
				request.Header.Set("ChatGPT-Account-Id", auth.AccountID)
			}
		} else {
			addOAuthBeta(request.Header, "oauth-2025-04-20")
		}

		return nil
	}

	var (
		selected    *networkProvider
		matchedHost bool
	)

	for index := range credentials.providers {
		provider := &credentials.providers[index]
		key := credentials.keys[provider.name]

		if key == "" || identity != provider.host {
			continue
		}

		matchedHost = true

		if !provider.permits(request) {
			continue
		}

		// Ambiguous destinations must never pick a credential by map iteration order.
		if selected != nil {
			return errCredentialEndpoint
		}

		selected = provider
	}

	if selected == nil {
		if matchedHost {
			return errCredentialEndpoint
		}

		return nil
	}

	key := credentials.keys[selected.name]

	if selected.bearer {
		key = "Bearer " + key
	}

	request.Header.Set(selected.header, key)

	return nil
}

func LoadCredentials(adapter, dataDirectory string) (*Credentials, error) {
	credentials := &Credentials{
		placeholder: "{}",
		oauth:       make(map[string]*oauthCredential, 2),
	}

	if adapter == "" || adapter == "none" {
		return credentials, nil
	}

	store := new(oauthStore)

	stored, err := store.loadCredentials()
	if err != nil {
		return nil, err
	}

	placeholders := make(map[string]networkAuth, len(stored))
	imports := make([]opencode.Entry, 0, len(stored))
	configuration := credentialGuestConfiguration{Provider: make(map[string]credentialGuestProvider)}

	credentials.keys = make(map[string]string, len(stored))
	credentials.providers = make([]networkProvider, 0, len(stored))

	var baseURLs map[string]string

	for name, auth := range stored {
		var provider networkProvider

		account := store.accounts[name]

		if name == "openai" {
			// The proxy cannot forward WebSocket upgrades.
			configuration.Provider[name] = credentialGuestProvider{Options: credentialGuestOptions{Transport: "http"}}
		}

		for index := range networkProviders {
			if networkProviders[index].name == name {
				provider = networkProviders[index]

				break
			}
		}

		if auth.Type == "oauth" {
			if name != "openai" && name != "anthropic" {
				return nil, fmt.Errorf("OpenCode provider %q: OAuth is unsupported", name)
			}

			if !validOAuthAuth(auth) {
				return nil, fmt.Errorf("OpenCode provider %q: invalid OAuth credentials; log in again on the host", name)
			}

			credentials.oauth[name] = &oauthCredential{auth: auth, gate: make(chan struct{}, 1)}
			credentials.providers = append(credentials.providers, provider)

			if account.method == "" {
				account.method = "oauth"

				if name == "openai" {
					account.method = "chatgpt-browser"
				}
			}

			if account.id == "" {
				account.id = auth.AccountID
			}

			entry := opencode.Placeholder(name, account.id, account.method)
			imports = append(imports, entry)

			// V1 only knows Codex OAuth. Token sharing uses the normal API endpoint.
			if account.clientID != "" {
				placeholders[name] = networkAuth{Type: "api", Key: opencode.Token}
			} else {
				placeholders[name] = networkAuth{Type: "oauth", Access: opencode.Token, Refresh: opencode.Token, Expires: entry.Value.Expires}
			}

			continue
		}

		if auth.Type != "api" {
			return nil, fmt.Errorf("OpenCode provider %q: unsupported credential type", name)
		}

		if auth.Key == "" || len(auth.Key) > 16384 || strings.ContainsAny(auth.Key, "\r\n\x00") {
			return nil, fmt.Errorf("OpenCode provider %q: invalid API key", name)
		}

		if provider.name == "" {
			if baseURLs == nil {
				baseURLs, err = loadOpenCodeBaseURLs()
				if err != nil {
					return nil, err
				}
			}

			provider, err = genericNetworkProvider(name, baseURLs[name])
			if err != nil {
				return nil, err
			}

			configuration.Provider[name] = credentialGuestProvider{Options: credentialGuestOptions{BaseURL: baseURLs[name]}}
		}

		credentials.providers = append(credentials.providers, provider)
		credentials.keys[name] = auth.Key

		placeholders[name] = networkAuth{Type: "api", Key: opencode.Token}
		imports = append(imports, opencode.Placeholder(name, account.id, ""))
	}

	slices.SortFunc(imports, func(left, right opencode.Entry) int {
		return strings.Compare(left.IntegrationID, right.IntegrationID)
	})

	credentials.imports, err = json.Marshal(imports)
	if err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(placeholders)
	if err != nil {
		return nil, err
	}

	credentials.placeholder = string(encoded)

	if len(credentials.oauth) > 0 {
		err = store.prepare(dataDirectory)
		if err != nil {
			return nil, err
		}

		credentials.store = store
	}

	if len(configuration.Provider) > 0 {
		encoded, err = json.Marshal(configuration)
		if err != nil {
			return nil, err
		}

		credentials.configuration = string(encoded)
	}

	return credentials, nil
}

func apiCredentialDestination(name string, request *http.Request) bool {
	// Do not normalize paths: encoded aliases and neighboring APIs must not inherit host authority.
	if request.URL.RawPath != "" {
		return false
	}

	endpoint := request.URL.Path

	switch request.Method {
	case http.MethodGet:
		switch name {
		case "openai", "anthropic", "mistral":
			return endpoint == "/v1/models"
		case "openrouter":
			return endpoint == "/api/v1/models"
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
			return endpoint == "/api/v1/chat/completions" || endpoint == "/api/v1/responses"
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

func networkAuthPath() (string, error) {
	directory := os.Getenv("XDG_DATA_HOME")
	if directory == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}

		directory = filepath.Join(home, ".local", "share")
	}

	return filepath.Join(directory, "opencode", "auth.json"), nil
}

func readNetworkFile(filename string, limit int64) ([]byte, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}

	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("network configuration file is not regular or exceeds its size limit")
	}

	// Only bounded local configuration is read here, never proxied HTTP bodies.
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("network configuration file exceeds its size limit")
	}

	return data, err
}
