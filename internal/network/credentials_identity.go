package network

import (
	"crypto/sha256"
	"encoding/json"
)

type credentialIdentity struct {
	Keys          map[string]string
	Accounts      map[string]string
	Credentials   map[string]string `json:",omitempty"`
	Placeholder   string
	Configuration string
}

func (credentials *Credentials) CompatibilityKey() ([32]byte, error) {
	accounts := make(map[string]string, len(credentials.oauth))
	ids := make(map[string]string, len(credentials.oauth))

	for name, credential := range credentials.oauth {
		accounts[name] = credential.auth.AccountID

		if account, ok := credentials.store.accounts[name]; ok {
			ids[name] = account.id
		}
	}

	// Refresh/access tokens rotate while a VM is running. Compare policy and
	// known account identities, never transient tokens or guest placeholders alone.
	identity := credentialIdentity{
		Keys:          credentials.keys,
		Accounts:      accounts,
		Credentials:   ids,
		Placeholder:   credentials.placeholder,
		Configuration: credentials.configuration,
	}

	encoded, err := json.Marshal(identity)
	if err != nil {
		return [32]byte{}, err
	}

	return sha256.Sum256(encoded), nil
}
