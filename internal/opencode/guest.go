package opencode

import (
	"encoding/json"
	"slices"
	"strings"
)

// Account describes the guest sign-in method without any host key or token.
type Account struct {
	Provider string
	ID       string
	Method   string
	BaseURL  string
}

type Guest struct {
	Auth          string
	Imports       json.RawMessage
	Configuration string
}

type configuration struct {
	Provider map[string]provider `json:"provider"`
}

type provider struct {
	Options options `json:"options"`
}

type options struct {
	BaseURL   string `json:"baseURL,omitempty"`
	Transport string `json:"transport,omitempty"`
}

func Configure(accounts []Account) (Guest, error) {
	placeholders := make(map[string]Value, len(accounts))
	imports := make([]Entry, 0, len(accounts))
	config := configuration{Provider: make(map[string]provider, len(accounts))}

	for index := range accounts {
		account := &accounts[index]
		name := account.Provider
		entry := Placeholder(name, account.ID, account.Method)
		imports = append(imports, entry)

		// V1 only knows Codex OAuth. Token sharing uses the normal API endpoint.
		if account.Method == "" || account.Method == "chatgpt-token-sharing" {
			placeholders[name] = Value{Type: "api", Key: Token}
		} else {
			placeholders[name] = Value{Type: "oauth", Access: Token, Refresh: Token, Expires: entry.Value.Expires}
		}

		if name == "openai" {
			// The proxy cannot forward WebSocket upgrades.
			config.Provider[name] = provider{Options: options{Transport: "http"}}
		} else if account.BaseURL != "" {
			config.Provider[name] = provider{Options: options{BaseURL: account.BaseURL}}
		}
	}

	// Stable import order keeps the reconciliation marker independent of map order.
	slices.SortFunc(imports, func(left, right Entry) int {
		return strings.Compare(left.IntegrationID, right.IntegrationID)
	})

	entries, err := json.Marshal(imports)
	if err != nil {
		return Guest{}, err
	}

	auth, err := json.Marshal(placeholders)
	if err != nil {
		return Guest{}, err
	}

	guest := Guest{Auth: string(auth), Imports: entries}

	if len(config.Provider) != 0 {
		encoded, err := json.Marshal(config)
		if err != nil {
			return Guest{}, err
		}

		guest.Configuration = string(encoded)
	}

	return guest, nil
}
