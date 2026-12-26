package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"strings"

	"github.com/coalaura/contain/internal/network"
	"github.com/coalaura/contain/internal/opencode"
)

type guestCredentials struct {
	command       string
	auth          []byte
	imports       []byte
	configuration []byte
}

type openCodeConfiguration struct {
	Provider map[string]openCodeProvider `json:"provider"`
}

type openCodeProvider struct {
	Options openCodeOptions `json:"options"`
}

type openCodeOptions struct {
	BaseURL   string `json:"baseURL,omitempty"`
	Transport string `json:"transport,omitempty"`
}

//go:embed credentials_guest.sh
var guestCredentialsScript []byte

func (guest *guestCredentials) configureOpenCode(accounts []network.CredentialAccount) error {
	placeholders := make(map[string]opencode.Value, len(accounts))
	imports := make([]opencode.Entry, 0, len(accounts))
	config := openCodeConfiguration{Provider: make(map[string]openCodeProvider, len(accounts))}

	for index := range accounts {
		account := &accounts[index]
		name := account.Provider
		entry := opencode.Placeholder(name, account.ID, account.Method)
		imports = append(imports, entry)

		// V1 only knows Codex OAuth. Token sharing uses the normal API endpoint.
		if account.Method == "" || account.Method == "chatgpt-token-sharing" {
			placeholders[name] = opencode.Value{Type: "api", Key: opencode.Token}
		} else {
			placeholders[name] = opencode.Value{Type: "oauth", Access: opencode.Token, Refresh: opencode.Token, Expires: entry.Value.Expires}
		}

		if name == "openai" {
			// The proxy cannot forward WebSocket upgrades.
			config.Provider[name] = openCodeProvider{Options: openCodeOptions{Transport: "http"}}
		} else if account.BaseURL != "" {
			config.Provider[name] = openCodeProvider{Options: openCodeOptions{BaseURL: account.BaseURL}}
		}
	}

	var err error

	guest.imports, err = json.Marshal(imports)
	if err != nil {
		return err
	}

	guest.auth, err = json.Marshal(placeholders)
	if err != nil {
		return err
	}

	if len(config.Provider) != 0 {
		guest.configuration, err = json.Marshal(config)
	}

	return err
}

func prepareGuestCredentials(accounts []network.CredentialAccount) (guestCredentials, error) {
	var command strings.Builder

	command.WriteString(". /run/contain-guest/credentials.sh " + opencode.Token)

	for index := range accounts {
		variable := accounts[index].KeyEnv
		if variable != "" {
			command.WriteByte(' ')
			command.WriteString(variable)
		}
	}

	guest := guestCredentials{command: command.String()}
	err := guest.configureOpenCode(accounts)

	return guest, err
}

func warnGuestCredentials(output []byte) {
	for line := range bytes.Lines(output) {
		var message string

		switch string(bytes.TrimSpace(line)) {
		case "CONTAIN_CREDENTIAL_ERROR:opencode":
			message = "Guest OpenCode credential setup failed."
		case "CONTAIN_CREDENTIAL_ERROR:codex":
			message = "Guest Codex credential setup failed."
		case "CONTAIN_CREDENTIAL_ERROR:environment":
			message = "Could not set a guest API key environment variable."
		default:
			continue
		}

		log.Warnln(message)

		if imageOwner != nil {
			imageOwner.startupStep("Warning: " + message + "\n")
		}
	}
}
