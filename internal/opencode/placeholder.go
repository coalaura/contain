// Package opencode provisions guest placeholders until V2 supports
// OPENCODE_AUTH_CONTENT again: https://github.com/anomalyco/opencode/issues/36990
package opencode

import (
	"crypto/sha256"
	"encoding/hex"
)

const (
	Token    = "host-managed-placeholder"
	idPrefix = "cred_host_managed_"
	idBytes  = 16
	label    = "Host managed"
	expires  = 4102444800000 // 2100-01-01 UTC
)

// Entry is the public auth export/import format. Never copy a host value or metadata.
type Entry struct {
	ID            string `json:"id"`
	IntegrationID string `json:"integrationID"`
	Label         string `json:"label"`
	Active        bool   `json:"active"`
	Value         Value  `json:"value"`
}

type Value struct {
	Type     string `json:"type"`
	Key      string `json:"key,omitempty"`
	MethodID string `json:"methodID,omitempty"`
	Access   string `json:"access,omitempty"`
	Refresh  string `json:"refresh,omitempty"`
	Expires  int64  `json:"expires,omitempty"`
}

func Placeholder(provider, account, method string) Entry {
	// Import skips existing IDs, even when the value changed. Give each
	// account and method its own opaque ID, independent of rotating tokens.
	sum := sha256.Sum256([]byte(provider + "\x00" + account + "\x00" + method))

	return Entry{
		ID:            idPrefix + hex.EncodeToString(sum[:idBytes]),
		IntegrationID: provider,
		Label:         label,
		Active:        true,
		Value:         placeholderValue(method),
	}
}

func placeholderValue(method string) Value {
	if method == "" {
		return Value{Type: "key", Key: Token}
	}

	return Value{Type: "oauth", MethodID: method, Access: Token, Refresh: Token, Expires: expires}
}
