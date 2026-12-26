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
	// Refresh/access tokens rotate while a VM is running. Compare policy and
	// known account identities, never transient tokens or guest placeholders alone.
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

		identity.AccountID = provider.oauth.auth.AccountID
		identity.ClientID = store.accounts[provider.name].clientID
		identity.Source = store.source
	}

	encoded, err := json.Marshal(identity)
	if err != nil {
		return [32]byte{}, err
	}

	return sha256.Sum256(encoded), nil
}
