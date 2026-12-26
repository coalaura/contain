package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/coalaura/contain/internal/pathutil"
)

type oauthStore struct {
	directory   string
	source      string
	accountID   string
	environment map[string]json.RawMessage
	accounts    map[string]openCodeAccount
}

type oauthRotation struct {
	Source   string      `json:"source"`
	ID       string      `json:"id,omitempty"`
	Original string      `json:"original"`
	Auth     networkAuth `json:"auth"`
}

func (store *oauthStore) loadOpenCode(selection CredentialSelection) (map[string]networkAuth, error) {
	content, exists := os.LookupEnv("OPENCODE_AUTH_CONTENT")
	if exists {
		if len(content) > 1024*1024 {
			return nil, errors.New("OpenCode credential store exceeds 1 MiB")
		}

		store.source = "OPENCODE_AUTH_CONTENT"

		err := json.Unmarshal([]byte(content), &store.environment)
		if err != nil || store.environment == nil {
			return nil, errors.New("invalid host OpenCode credential JSON")
		}
	} else {
		filename, err := networkAuthPath()
		if err != nil {
			return nil, err
		}

		store.source = openCodeDatabasePath(filename)

		stored, err := store.loadDatabase(selection)
		if err != nil || stored != nil {
			return stored, err
		}

		store.source = filename
	}

	entries, err := store.read()
	if err != nil {
		return nil, err
	}

	stored := make(map[string]networkAuth, len(entries))

	for name, entry := range entries {
		if !selection.AllOpenCode && selection.Providers[name] != "opencode" {
			delete(store.environment, name)

			continue
		}

		var auth networkAuth

		err = json.Unmarshal(entry, &auth)
		if err != nil {
			return nil, errors.New("invalid host OpenCode credential JSON")
		}

		stored[name] = auth
	}

	return stored, nil
}

func (store *oauthStore) prepare(dataDirectory string) error {
	store.directory = filepath.Join(dataDirectory, "network", "auth")

	err := os.MkdirAll(store.directory, 0700)
	if err != nil {
		return errors.New("create host OAuth rotation directory")
	}

	err = protectNetworkDirectory(store.directory)
	if err != nil {
		return errors.New("protect host OAuth rotation directory")
	}

	if store.environment == nil {
		store.source, err = filepath.Abs(store.source)
		if err == nil {
			store.source, err = filepath.EvalSymlinks(store.source)
		}

		if err != nil {
			return errors.New("resolve host OAuth credential source")
		}
	}

	return nil
}

func (store *oauthStore) authorization(ctx context.Context, name string, gateway *Gateway) (networkAuth, error) {
	if name != "openai" {
		return networkAuth{}, errors.New("unsupported OAuth provider")
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	lock, err := lockOAuthStore(ctx, filepath.Join(store.directory, "lock"))
	if err != nil {
		return networkAuth{}, errors.New("lock host OAuth rotation store")
	}

	defer lock.Close()

	original, raw, err := store.readOAuth(ctx, name)
	if err != nil {
		return networkAuth{}, err
	}

	if !validOAuthAuth(original) {
		return networkAuth{}, errors.New("host OAuth credentials changed or are invalid; restart contain after signing in")
	}

	if original.resolvedAccountID() != store.accountID {
		return networkAuth{}, errOAuthAccountChanged
	}

	rotations, err := store.rotations()
	if err != nil {
		return networkAuth{}, err
	}

	// Keep the raw login for journal matching and compare-and-swap writeback.
	loaded := original
	loaded.AccountID = store.accountID

	auth := loaded
	account := store.accounts[name]

	fingerprint := oauthFingerprint(original)
	rotation := rotations[name]

	if rotation.Source == store.source && rotation.ID == account.id && rotation.Original == fingerprint {
		if !validOAuthAuth(rotation.Auth) {
			return networkAuth{}, errors.New("invalid saved host OAuth rotation")
		}

		auth = rotation.Auth
		auth.AccountID = auth.resolvedAccountID()

		if store.accountID != "" && auth.AccountID != store.accountID {
			return networkAuth{}, errOAuthAccountChanged
		}
	}

	_, retired := rotations["anthropic"]

	refresh := !oauthFresh(auth)
	if refresh {
		auth, err = gateway.refreshOpenAI(ctx, account.clientID, auth)
		if err != nil {
			return networkAuth{}, err
		}

		rotations[name] = oauthRotation{Source: store.source, ID: account.id, Original: fingerprint, Auth: auth}
	}

	if refresh || retired {
		delete(rotations, "anthropic")

		// Journal the rotated token before updating OpenCode, so a failed writeback
		// cannot lose the provider's newly issued, single-use refresh token.
		err = writeOAuthJSON(filepath.Join(store.directory, "tokens.json"), rotations)
		if err != nil {
			return networkAuth{}, errors.New("persist host OAuth rotation; sign in again if the refresh token was rotated")
		}
	}

	if store.environment == nil && auth != loaded {
		if store.accounts != nil {
			err = store.persistDatabaseOAuth(ctx, name, raw, auth)
		} else {
			err = store.persist(name, original, auth)
		}

		if err != nil {
			return networkAuth{}, err
		}
	}

	return auth, nil
}

func (store *oauthStore) readOAuth(ctx context.Context, name string) (networkAuth, []byte, error) {
	if store.accounts != nil {
		return store.readDatabaseOAuth(ctx, name)
	}

	stored, err := store.read()
	if err != nil {
		return networkAuth{}, nil, err
	}

	var auth networkAuth

	err = json.Unmarshal(stored[name], &auth)
	if err != nil {
		return networkAuth{}, nil, errors.New("host OAuth credentials changed or are invalid; restart contain after signing in")
	}

	return auth, nil, nil
}

func (store *oauthStore) read() (map[string]json.RawMessage, error) {
	if store.environment != nil {
		return store.environment, nil
	}

	data, err := readNetworkFile(store.source, 1024*1024)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("OpenCode credentials not found on host")
	}

	if err != nil {
		return nil, errors.New("read host OpenCode credentials")
	}

	var stored map[string]json.RawMessage

	err = json.Unmarshal(data, &stored)
	if err != nil || stored == nil {
		return nil, errors.New("invalid host OpenCode credential JSON")
	}

	return stored, nil
}

func (store *oauthStore) rotations() (map[string]oauthRotation, error) {
	rotations := make(map[string]oauthRotation, 2)

	data, err := readNetworkFile(filepath.Join(store.directory, "tokens.json"), 256*1024)
	if errors.Is(err, os.ErrNotExist) {
		return rotations, nil
	}

	if err != nil {
		return nil, errors.New("read host OAuth rotation store")
	}

	err = json.Unmarshal(data, &rotations)
	if err != nil || rotations == nil || len(rotations) > 2 {
		return nil, errors.New("invalid host OAuth rotation store")
	}

	return rotations, nil
}

func (store *oauthStore) persist(name string, original, auth networkAuth) error {
	// Re-read before replacement: retain unrelated providers and unknown fields,
	// and refuse to overwrite a login changed since this refresh began.
	stored, err := store.read()
	if err != nil {
		return err
	}

	var current networkAuth

	err = json.Unmarshal(stored[name], &current)
	if err != nil || current != original {
		return errors.New("host OAuth login changed during refresh; restart contain")
	}

	var fields map[string]json.RawMessage

	err = json.Unmarshal(stored[name], &fields)
	if err != nil {
		return errors.New("invalid host OAuth entry")
	}

	fields["access"], _ = json.Marshal(auth.Access)
	fields["refresh"], _ = json.Marshal(auth.Refresh)
	fields["expires"], _ = json.Marshal(auth.Expires)

	if auth.AccountID != "" {
		fields["accountId"], _ = json.Marshal(auth.AccountID)
	}

	stored[name], err = json.Marshal(fields)
	if err != nil {
		return errors.New("encode host OAuth entry")
	}

	err = writeOAuthJSON(store.source, stored)
	if err != nil {
		return errors.New("write host OpenCode credentials; rotated token retained in host rotation store")
	}

	return nil
}

func oauthFingerprint(auth networkAuth) string {
	encoded, _ := json.Marshal(auth)
	digest := sha256.Sum256(encoded)

	return hex.EncodeToString(digest[:])
}

func writeOAuthJSON(filename string, value any) error {
	return pathutil.WriteAtomic(filename, ".contain-auth-*", func(file *os.File) error {
		err := protectOAuthFile(file.Name())
		if err != nil {
			return err
		}

		err = json.NewEncoder(file).Encode(value)
		if err != nil {
			return err
		}

		info, err := file.Stat()
		if err != nil {
			return err
		}

		if info.Size() > 1024*1024 {
			return errors.New("host OAuth credential file exceeds size limit")
		}

		return nil
	})
}

func lockOAuthStore(ctx context.Context, filename string) (*os.File, error) {
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		locked, lockErr := tryOAuthLock(file)
		if lockErr != nil {
			file.Close()

			return nil, lockErr
		}

		if locked {
			return file, nil
		}

		select {
		case <-ctx.Done():
			file.Close()

			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
