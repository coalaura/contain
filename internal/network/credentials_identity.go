package network

import (
	"crypto/sha256"
	"encoding/json"

	"github.com/coalaura/contain/internal/opencode"
)

type credentialIdentity struct {
	Keys      map[string]string
	AccountID string
	ClientID  string
	Source    string
	OpenCode  opencode.Guest
}

func (credentials *Credentials) CompatibilityKey() ([32]byte, error) {
	identity := credentialIdentity{
		Keys:     make(map[string]string, len(credentials.providers)),
		OpenCode: credentials.OpenCode,
	}

	for index := range credentials.providers {
		provider := &credentials.providers[index]
		if provider.oauth == nil {
			identity.Keys[provider.name] = provider.key

			continue
		}

		store := provider.oauth.store

		// An environment login is immutable for the VM's lifetime. Pin its
		// original refresh token only in this host-side compatibility hash.
		if store.environment != nil {
			identity.Keys[provider.name] = store.environment.Refresh
		}

		identity.AccountID = provider.oauth.identity
		identity.ClientID = store.accounts[provider.name].clientID
		identity.Source = store.source
	}

	encoded, err := json.Marshal(identity)
	if err != nil {
		return [32]byte{}, err
	}

	return sha256.Sum256(encoded), nil
}
