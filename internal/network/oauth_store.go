package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/coalaura/contain/internal/pathutil"
)

const (
	oauthEnvironment  = "OPENCODE_AUTH_CONTENT"
	oauthLoginLimit   = 32
	oauthFileLimit    = 1024 * 1024
	errOAuthStoreFull = oauthFailure("host OAuth rotation store is full")
)

type oauthStore struct {
	directory   string
	source      string
	environment *networkAuth
	accounts    map[string]openCodeAccount
}

type oauthJournal struct {
	Logins    []oauthRotation `json:"openaiLogins,omitempty"`
	Legacy    *oauthRotation  `json:"openai,omitempty"`
	Anthropic json.RawMessage `json:"anthropic,omitempty"`
}

type oauthRotation struct {
	Source   string      `json:"source"`
	ID       string      `json:"id,omitempty"`
	Login    string      `json:"login,omitempty"`
	Original string      `json:"original"`
	Input    string      `json:"input,omitempty"` // Fingerprint of the original refresh token.
	Written  bool        `json:"written,omitempty"`
	Auth     networkAuth `json:"auth"`
}

func (rotation *oauthRotation) identity() string {
	if rotation.Login != "" {
		// NUL cannot occur in an account ID.
		return "\x00" + rotation.Login
	}

	return rotation.Auth.AccountID
}

func (rotation *oauthRotation) replays(current *oauthRotation) bool {
	// Older journals only fingerprinted the entire credential. Metadata can
	// change during a failed writeback without replacing the consumed token.
	return rotation.Original == current.Original || rotation.Input == current.Input && !rotation.Written
}

// Only a confirmed writeback can be superseded by an unrelated refresh token.
// Reuse the slot, never the previous login's identity or credentials.
func (journal *oauthJournal) reserve(rotation oauthRotation, saved *oauthRotation) (*oauthRotation, error) {
	if saved == nil && rotation.Source != oauthEnvironment {
		for index := range journal.Logins {
			entry := &journal.Logins[index]

			if !entry.Written || entry.Source != rotation.Source || entry.ID != rotation.ID || entry.Auth.AccountID != rotation.Auth.AccountID {
				continue
			}

			// Keep the original login identity unless the same SQLite row
			// has a new refresh token and its account is still unresolved.
			if entry.Login != "" && (entry.ID == "" || entry.Auth.AccountID != "") {
				continue
			}

			saved = entry

			break
		}
	}

	if saved == nil {
		if len(journal.Logins) >= oauthLoginLimit {
			return nil, errOAuthStoreFull
		}

		journal.Logins = append(journal.Logins, oauthRotation{})
		saved = &journal.Logins[len(journal.Logins)-1]
	}

	rotation.Auth = networkAuth{Type: rotation.Auth.Type, Key: rotation.Auth.Key}
	*saved = rotation

	// Access, refresh and account ID can each expand sixfold in JSON.
	// Allow another 128 bytes for field names, expiry, writeback flag and newline.
	encoded, err := json.Marshal(journal)
	if err != nil || len(encoded)+3*6*credentialTokenLimit+128 > oauthFileLimit {
		return nil, errOAuthStoreFull
	}

	return saved, nil
}

func (store *oauthStore) loadOpenCode(selection CredentialSelection) (map[string]networkAuth, error) {
	var entries map[string]json.RawMessage

	content, exists := os.LookupEnv(oauthEnvironment)
	if exists {
		if len(content) > oauthFileLimit {
			return nil, errors.New("OpenCode credential store exceeds 1 MiB")
		}

		store.source = oauthEnvironment

		err := json.Unmarshal([]byte(content), &entries)
		if err != nil || entries == nil {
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

		entries, err = store.read()
		if err != nil {
			return nil, err
		}
	}

	stored := make(map[string]networkAuth, len(entries))

	for name, entry := range entries {
		if !selection.AllOpenCode && selection.Providers[name] != "opencode" {
			continue
		}

		var auth networkAuth

		err := json.Unmarshal(entry, &auth)
		if err != nil {
			return nil, errors.New("invalid host OpenCode credential JSON")
		}

		stored[name] = auth

		if exists && name == "openai" && auth.Type == "oauth" {
			store.environment = new(auth)
		}
	}

	return stored, nil
}

func (store *oauthStore) prepare(dataDirectory string) (*os.File, error) {
	store.directory = filepath.Join(dataDirectory, "network", "auth")

	err := os.MkdirAll(store.directory, 0700)
	if err != nil {
		return nil, errors.New("create host OAuth rotation directory")
	}

	err = protectNetworkDirectory(store.directory)
	if err != nil {
		return nil, errors.New("protect host OAuth rotation directory")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	lock, err := lockOAuthStore(ctx, filepath.Join(store.directory, "lock"))
	if err != nil {
		return nil, errors.New("lock host OAuth rotation store")
	}

	return lock, nil
}

func (store *oauthStore) resolveOAuth(original networkAuth, logins []oauthRotation) (oauthRotation, *oauthRotation, error) {
	digest := sha256.Sum256([]byte(original.Refresh))
	current := oauthRotation{
		Source:   store.source,
		ID:       store.accounts["openai"].id,
		Original: oauthFingerprint(original),
		Input:    hex.EncodeToString(digest[:]),
		Auth:     original,
	}

	err := current.Auth.checkAccount(original.Access)
	if err != nil {
		return oauthRotation{}, nil, err
	}

	var saved *oauthRotation

	for index := range logins {
		entry := &logins[index]
		if entry.Source != current.Source || entry.ID != current.ID {
			continue
		}

		if entry.replays(&current) {
			if saved != nil && saved.replays(&current) {
				return oauthRotation{}, nil, errors.New("conflicting host OAuth rotations")
			}

			saved = entry

			continue
		}

		// After writeback, follow the rotated refresh token. Separate logins
		// can share an account, and environment credentials never get written back.
		if saved == nil && store.environment == nil && entry.Auth.Refresh == original.Refresh && entry.Auth.AccountID == current.Auth.AccountID {
			saved = entry
		}
	}

	if saved != nil {
		current.Login = saved.Login
	}

	if current.Login == "" && current.Auth.AccountID == "" {
		// Keep the initial login stable even when a refresh later reveals its account.
		current.Login = current.Input
	}

	if saved == nil || !saved.replays(&current) {
		return current, saved, nil
	}

	if !validOAuthAuth(saved.Auth) {
		return oauthRotation{}, nil, errors.New("invalid saved host OAuth rotation")
	}

	err = saved.Auth.checkAccount(saved.Auth.Access)
	if err != nil {
		return oauthRotation{}, nil, err
	}

	if current.Auth.AccountID != "" && current.Auth.AccountID != saved.Auth.AccountID {
		return oauthRotation{}, nil, errOAuthAccountChanged
	}

	current.Auth = saved.Auth

	return current, saved, nil
}

func (credential *oauthCredential) loadAuthorization(ctx context.Context, name string, gateway *Gateway) (networkAuth, error) {
	if name != "openai" {
		return networkAuth{}, errors.New("unsupported OAuth provider")
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	store := credential.store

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

	journal, err := store.rotations()
	if err != nil {
		return networkAuth{}, err
	}

	rotation, saved, err := store.resolveOAuth(original, journal.Logins)
	if err != nil {
		return networkAuth{}, err
	}

	auth := rotation.Auth
	if rotation.identity() != credential.identity || credential.auth.AccountID != "" && auth.AccountID != credential.auth.AccountID {
		return networkAuth{}, errOAuthAccountChanged
	}

	migrate := journal.Legacy != nil || journal.Anthropic != nil

	journal.Legacy = nil
	journal.Anthropic = nil

	replay := saved != nil && saved.replays(&rotation)

	refresh := !oauthFresh(auth)
	if refresh {
		saved, err = journal.reserve(rotation, saved)
		if err != nil {
			return networkAuth{}, err
		}

		auth, err = gateway.refreshOpenAI(ctx, store.accounts[name].clientID, auth)
		if err != nil {
			return networkAuth{}, err
		}

		saved.Auth = auth
	} else if replay && (rotation.Login != saved.Login || saved.Input == "" || saved.Written && auth != original) {
		// Upgrade older rotations and protect a restored original until the
		// replay has been written back again.
		saved.Login = rotation.Login
		saved.Input = rotation.Input
		saved.Written = false

		migrate = true
	}

	filename := filepath.Join(store.directory, "tokens.json")

	if refresh || migrate {
		// Journal the rotated token before updating OpenCode, so a failed writeback
		// cannot lose the provider's newly issued, single-use refresh token.
		err = writeOAuthJSON(filename, journal)
		if err != nil {
			return networkAuth{}, errors.New("persist host OAuth rotation; sign in again if the refresh token was rotated")
		}
	}

	if store.environment == nil && (refresh || replay && auth != original) {
		if store.accounts != nil {
			err = store.persistDatabaseOAuth(ctx, name, raw, auth)
		} else {
			err = store.persist(name, original, auth)
		}

		if err != nil {
			return networkAuth{}, err
		}
	}

	// A matching output token also confirms a writeback interrupted before
	// this second journal write. Never infer success from the account alone.
	if store.environment == nil && saved != nil && !saved.Written {
		saved.Written = true

		err = writeOAuthJSON(filename, journal)
		if err != nil {
			return networkAuth{}, errors.New("update host OAuth rotation store")
		}
	}

	return auth, nil
}

func (store *oauthStore) readOAuth(ctx context.Context, name string) (networkAuth, []byte, error) {
	if store.environment != nil {
		return *store.environment, nil, nil
	}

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
	data, err := readNetworkFile(store.source, oauthFileLimit)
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

func (store *oauthStore) rotations() (*oauthJournal, error) {
	data, err := readNetworkFile(filepath.Join(store.directory, "tokens.json"), oauthFileLimit)
	if errors.Is(err, os.ErrNotExist) {
		return new(oauthJournal), nil
	}

	if err != nil {
		return nil, errors.New("read host OAuth rotation store")
	}

	var journal *oauthJournal

	err = json.Unmarshal(data, &journal)
	if err != nil || journal == nil {
		return nil, errors.New("invalid host OAuth rotation store")
	}

	if journal.Legacy != nil && !slices.Contains(journal.Logins, *journal.Legacy) {
		journal.Logins = append(journal.Logins, *journal.Legacy)
	}

	if len(journal.Logins) > oauthLoginLimit {
		return nil, errors.New("invalid host OAuth rotation store")
	}

	return journal, nil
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

		if info.Size() > oauthFileLimit {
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
