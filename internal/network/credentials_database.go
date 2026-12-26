package network

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// Migrated accounts may have NULL active flags. OpenCode breaks ties by creation time and ID.
const (
	openCodeAccountOrder  = `ORDER BY active DESC, time_created DESC, id DESC`
	activeOpenCodeAccount = `SELECT id FROM credential WHERE integration_id = ? ` + openCodeAccountOrder + ` LIMIT 1`

	openCodeAccounts = `
		WITH ranked AS (
			SELECT id, row_number() OVER (PARTITION BY integration_id ` + openCodeAccountOrder + `) AS position
			FROM credential WHERE integration_id IS NOT NULL AND integration_id NOT GLOB 'identity:*'
				AND (? OR integration_id IN (SELECT key FROM json_each(?) WHERE value = 'opencode'))
		)
		SELECT integration_id, id, CASE WHEN length(CAST(value AS BLOB)) <= 1048576 THEN CAST(value AS BLOB) END
		FROM credential JOIN ranked USING (id) WHERE position = 1`
)

type openCodeAccount struct {
	id       string
	method   string
	clientID string
}

type openCodeValue struct {
	networkAuth
	MethodID string           `json:"methodID"`
	Metadata openCodeMetadata `json:"metadata"`
}

type openCodeMetadata struct {
	AccountID string `json:"accountID"`
	ClientID  string `json:"clientID"`
}

var errOpenCodeDatabase = errors.New("read host OpenCode credential database; check SQLite access and OpenCode version")

func (store *oauthStore) loadDatabase(selection CredentialSelection) (map[string]networkAuth, error) {
	explicit := os.Getenv("OPENCODE_DB") != ""

	if store.source == ":memory:" {
		return nil, errors.New("cannot access an in-memory OpenCode database")
	}

	info, err := os.Stat(store.source)
	if !explicit && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil || !info.Mode().IsRegular() {
		return nil, errOpenCodeDatabase
	}

	database, err := openCodeDatabase(store.source, "ro")
	if err != nil {
		return nil, err
	}

	defer database.Close()

	var exists bool

	err = database.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'credential')`).Scan(&exists)
	if err != nil || explicit && !exists {
		return nil, errOpenCodeDatabase
	}

	// V1 also has an opencode.db. Once migrated, an empty table means the user signed out.
	if !exists {
		return nil, nil
	}

	// Filter before ranking or reading credential values, including the size limit.
	sources, err := json.Marshal(selection.Providers)
	if err != nil {
		return nil, err
	}

	rows, err := database.Query(openCodeAccounts, selection.AllOpenCode, string(sources))
	if err != nil {
		return nil, errOpenCodeDatabase
	}

	defer rows.Close()

	stored := make(map[string]networkAuth, len(networkProviders))
	store.accounts = make(map[string]openCodeAccount, len(networkProviders))

	remaining := 1024 * 1024

	for rows.Next() {
		var (
			name string
			id   string
			raw  []byte
		)

		err = rows.Scan(&name, &id, &raw)
		if err != nil || name == "" || id == "" {
			return nil, errOpenCodeDatabase
		}

		remaining -= len(name) + len(id) + len(raw)
		if remaining < 0 {
			return nil, errors.New("OpenCode credentials exceed 1 MiB")
		}

		auth, account, err := decodeOpenCodeValue(name, id, raw)
		if err != nil {
			return nil, err
		}

		store.accounts[name] = account
		stored[name] = auth
	}

	if rows.Err() != nil {
		return nil, errOpenCodeDatabase
	}

	return stored, nil
}

func (store *oauthStore) readDatabaseOAuth(ctx context.Context, name string) (networkAuth, []byte, error) {
	database, err := openCodeDatabase(store.source, "ro")
	if err != nil {
		return networkAuth{}, nil, err
	}

	defer database.Close()

	var (
		id  string
		raw []byte
	)

	row := database.QueryRowContext(ctx, `SELECT id, CAST(value AS BLOB) FROM credential WHERE id = (`+activeOpenCodeAccount+`) AND length(CAST(value AS BLOB)) <= 1048576`, name)

	err = row.Scan(&id, &raw)
	if err != nil {
		return networkAuth{}, nil, errOpenCodeDatabase
	}

	auth, account, err := decodeOpenCodeValue(name, id, raw)
	if err != nil || store.accounts[name] != account || auth.Type != "oauth" {
		return networkAuth{}, nil, errors.New("host OpenCode account changed; restart contain")
	}

	return auth, raw, nil
}

func (store *oauthStore) persistDatabaseOAuth(ctx context.Context, name string, raw []byte, auth networkAuth) error {
	database, err := openCodeDatabase(store.source, "rw")
	if err != nil {
		return err
	}

	defer database.Close()

	// Compare the entire original value and the active account in the same statement.
	// Never hold a SQLite write lock across the provider request.
	query := `UPDATE credential SET value = json_set(
		CASE WHEN ? = '' THEN value ELSE json_patch(value, json_object('metadata', json_object('accountID', ?))) END,
		'$.access', ?, '$.refresh', ?, '$.expires', ?
	), time_updated = ? WHERE id = ? AND value = CAST(? AS TEXT) AND id = (` + activeOpenCodeAccount + `)`

	account := store.accounts[name]

	result, err := database.ExecContext(ctx, query, auth.AccountID, auth.AccountID, auth.Access, auth.Refresh, auth.Expires, time.Now().UnixMilli(), account.id, raw, name)
	if err != nil {
		return errors.New("write host OpenCode credentials; rotated token retained in host rotation store")
	}

	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return errors.New("host OAuth login changed during refresh; restart contain")
	}

	return nil
}

func openCodeDatabasePath(auth string) string {
	filename := os.Getenv("OPENCODE_DB")
	if filename == "" {
		filename = "opencode.db"
	}

	if filename == ":memory:" || filepath.IsAbs(filename) {
		return filename
	}

	return filepath.Join(filepath.Dir(auth), filename)
}

func openCodeDatabase(filename, mode string) (*sql.DB, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, errOpenCodeDatabase
	}

	// Encode path delimiters so a filename cannot supply SQLite URI options.
	path := "/" + strings.TrimPrefix(filepath.ToSlash(absolute), "/")
	location := url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode + "&_busy_timeout=3000"}

	return sql.Open("sqlite3", location.String())
}

func decodeOpenCodeValue(name, id string, raw []byte) (networkAuth, openCodeAccount, error) {
	var value openCodeValue

	err := json.Unmarshal(raw, &value)
	if err != nil {
		return networkAuth{}, openCodeAccount{}, errors.New("invalid host OpenCode database credential")
	}

	account := openCodeAccount{id: id}
	auth := value.networkAuth

	switch auth.Type {
	case "key":
		auth.Type = "api"
	case "oauth":
		account.method = value.MethodID
		auth.AccountID = value.Metadata.AccountID

		if name != "openai" {
			break
		}

		// OpenCode migrates browser logins with a registered client ID to token sharing.
		legacy := value.MethodID == "chatgpt-browser" && value.Metadata.ClientID == ""
		if legacy || value.MethodID == "chatgpt-headless" {
			break
		}

		if value.MethodID != "chatgpt-token-sharing" && value.MethodID != "chatgpt-browser" {
			return networkAuth{}, openCodeAccount{}, errors.New("unsupported OpenCode OpenAI OAuth method")
		}

		account.method = "chatgpt-token-sharing"

		account.clientID = value.Metadata.ClientID
		if !validCredentialToken(account.clientID) {
			return networkAuth{}, openCodeAccount{}, errors.New("invalid OpenCode ChatGPT client ID; reconnect on the host")
		}
	default:
		return networkAuth{}, openCodeAccount{}, fmt.Errorf("OpenCode provider %q: unsupported credential type", name)
	}

	return auth, account, nil
}
