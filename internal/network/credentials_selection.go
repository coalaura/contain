package network

import (
	"errors"
	"fmt"
	"strings"
)

type CredentialSelection struct {
	AllOpenCode bool
	Providers   map[string]string
}

var errCredentialSelection = errors.New("machine.network.credentials must be none, opencode or a provider map with opencode or env sources")

func (selection *CredentialSelection) UnmarshalYAML(decode func(any) error) error {
	var value any

	err := decode(&value)
	if err != nil {
		return err
	}

	*selection = CredentialSelection{}

	switch typed := value.(type) {
	case nil:
	case string:
		if typed != "" && typed != "none" && typed != "opencode" {
			return errCredentialSelection
		}

		selection.AllOpenCode = typed == "opencode"
	case map[string]any:
		selection.Providers = make(map[string]string, len(typed))

		for name, source := range typed {
			text, ok := source.(string)
			if !ok {
				return errCredentialSelection
			}

			selection.Providers[name] = text
		}
	default:
		return errCredentialSelection
	}

	return selection.validate()
}

func (selection CredentialSelection) MarshalYAML() (any, error) {
	if selection.AllOpenCode {
		return "opencode", nil
	}

	if len(selection.Providers) == 0 {
		return "none", nil
	}

	return selection.Providers, nil
}

func (selection CredentialSelection) validate() error {
	for name, source := range selection.Providers {
		if selection.AllOpenCode || !validProviderName(name) || source != "env" && source != "opencode" {
			return errCredentialSelection
		}

		if source == "env" && networkProviders[name].environment == "" {
			return fmt.Errorf("machine.network.credentials: no API key environment variable for provider %q", name)
		}
	}

	return nil
}

func (selection CredentialSelection) usesOpenCode() bool {
	if selection.AllOpenCode {
		return true
	}

	for _, source := range selection.Providers {
		if source == "opencode" {
			return true
		}
	}

	return false
}

func validProviderName(name string) bool {
	return name != "" && strings.TrimSpace(name) == name && !strings.ContainsAny(name, "\r\n\x00") && !strings.HasPrefix(name, "identity:")
}
