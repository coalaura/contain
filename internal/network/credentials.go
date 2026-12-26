package network

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/coalaura/contain/internal/mount"
)

const credentialTokenLimit = 16384

type networkAuth struct {
	Type      string `json:"type"`
	Key       string `json:"key,omitempty"`
	Access    string `json:"access,omitempty"`
	Refresh   string `json:"refresh,omitempty"`
	Expires   int64  `json:"expires,omitempty"`
	AccountID string `json:"accountId,omitempty"`
}

type Credentials struct {
	providers []networkProvider
	Accounts  []CredentialAccount
}

// CredentialAccount describes a selection on the host. Only built-in API
// keys have an environment variable; never derive one from a provider ID.
type CredentialAccount struct {
	Provider string
	ID       string
	Method   string
	BaseURL  string
	KeyEnv   string
}

func (config Config) LoadCredentials(dataDirectory string, mounts []mount.Mount) (*Credentials, error) {
	selection := config.Credentials

	err := selection.validate()
	if err != nil {
		return nil, err
	}

	if !config.InspectHTTPS() {
		return &Credentials{}, nil
	}

	store := new(oauthStore)

	// Read OpenCode and the rotation journal as one snapshot. On Windows,
	// an open reader can also prevent atomic replacement of either file.
	if selection.AllOpenCode || selection.Providers["openai"] == "opencode" {
		lock, err := store.prepare(dataDirectory)
		if err != nil {
			return nil, err
		}

		defer lock.Close()
	}

	stored, err := selection.load(store)
	if err != nil {
		return nil, err
	}

	credentials := &Credentials{
		providers: make([]networkProvider, 0, len(stored)),
		Accounts:  make([]CredentialAccount, 0, len(stored)),
	}

	var workspace string

	if len(mounts) != 0 {
		workspace = mounts[0].HostPath
	}

	baseURLs, err := loadOpenCodeBaseURLs(stored, workspace)
	if err != nil {
		return nil, err
	}

	if stored["openai"].Type == "oauth" && store.environment == nil {
		store.source, err = filepath.Abs(store.source)
		if err == nil {
			store.source, err = filepath.EvalSymlinks(store.source)
		}

		if err != nil {
			return nil, errors.New("resolve host OAuth credential source")
		}
	}

	for name, auth := range stored {
		if !validProviderName(name) {
			return nil, errors.New("invalid host credential provider name")
		}

		baseURL := baseURLs[name]

		provider, err := authorizeProvider(name, auth, baseURL, store)
		if err != nil {
			return nil, err
		}

		credentials.providers = append(credentials.providers, provider)

		account := store.accounts[name]
		if provider.oauth != nil && account.method == "" {
			account.method = "chatgpt-browser"
			account.id = provider.oauth.identity
		}

		selected := CredentialAccount{Provider: name, ID: account.id, Method: account.method, BaseURL: baseURL}

		if auth.Type == "api" {
			selected.KeyEnv = networkProviders[name].environment
		}

		credentials.Accounts = append(credentials.Accounts, selected)
	}

	// Both the VM compatibility key and the guest import marker need stable ordering.
	slices.SortFunc(credentials.Accounts, func(left, right CredentialAccount) int {
		return strings.Compare(left.Provider, right.Provider)
	})

	return credentials, nil
}

func (selection CredentialSelection) load(store *oauthStore) (map[string]networkAuth, error) {
	var stored map[string]networkAuth

	if selection.usesOpenCode() {
		var err error

		stored, err = store.loadOpenCode(selection)
		if err != nil {
			return nil, err
		}
	} else {
		stored = make(map[string]networkAuth, len(selection.Providers))
	}

	for name, source := range selection.Providers {
		if source == "opencode" {
			if _, found := stored[name]; !found {
				return nil, fmt.Errorf("OpenCode provider %q: no host credential found", name)
			}

			continue
		}

		variable := networkProviders[name].environment

		key := os.Getenv(variable)
		if key == "" {
			return nil, fmt.Errorf("provider %q requires host %s", name, variable)
		}

		stored[name] = networkAuth{Type: "api", Key: key}
	}

	return stored, nil
}

func validCredentialToken(value string) bool {
	if len(value) == 0 || len(value) > credentialTokenLimit {
		return false
	}

	for index := range len(value) {
		if value[index] < 33 || value[index] > 126 {
			return false
		}
	}

	return true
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
