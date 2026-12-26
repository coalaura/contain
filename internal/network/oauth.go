package network

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	oauthRefreshMargin     = time.Minute
	errOAuthAccountChanged = oauthFailure("host OAuth account changed; restart contain")
)

type oauthFailure string

type oauthCredential struct {
	auth   networkAuth
	store  *oauthStore
	gate   chan struct{}
	loaded bool
}

type oauthBackoff struct {
	retryAfter time.Time
	failure    error
}

type oauthClaims struct {
	AccountID      string              `json:"chatgpt_account_id"`
	Authentication oauthAccount        `json:"https://api.openai.com/auth"`
	Organizations  []oauthOrganization `json:"organizations"`
}

type oauthAccount struct {
	AccountID string `json:"chatgpt_account_id"`
}

type oauthOrganization struct {
	ID string `json:"id"`
}

func (failure oauthFailure) Error() string {
	return string(failure)
}

func (auth networkAuth) resolvedAccountID() string {
	if auth.AccountID != "" {
		return auth.AccountID
	}

	return oauthAccountID(auth.Access)
}

func (credential *oauthCredential) authorization(ctx context.Context, name string, gateway *Gateway) (networkAuth, error) {
	select {
	case credential.gate <- struct{}{}:
		defer func() {
			<-credential.gate
		}()
	case <-ctx.Done():
		return networkAuth{}, ctx.Err()
	}

	if ctx.Err() != nil {
		return networkAuth{}, ctx.Err()
	}

	if gateway.ctx.Err() != nil {
		return networkAuth{}, gateway.ctx.Err()
	}

	// Another session may have refreshed the credential during this one's backoff.
	if credential.loaded && oauthFresh(credential.auth) {
		return credential.auth, nil
	}

	// Provider gates serialize refreshes across sessions. Different providers
	// can still access the same gateway's backoff map concurrently.
	gateway.mutex.Lock()
	backoff := gateway.oauthBackoff[name]
	gateway.mutex.Unlock()

	if time.Now().Before(backoff.retryAfter) {
		return networkAuth{}, backoff.failure
	}

	auth, err := credential.store.authorization(ctx, name, gateway)
	if err != nil {
		// Refresh uses this session's DNS grants and sockets. Keep backoff
		// local even when a transport error hides the cancellation cause.
		if ctx.Err() == nil && gateway.ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			gateway.mutex.Lock()

			if gateway.oauthBackoff == nil {
				gateway.oauthBackoff = make(map[string]oauthBackoff, 2)
			}

			gateway.oauthBackoff[name] = oauthBackoff{retryAfter: time.Now().Add(30 * time.Second), failure: err}
			gateway.mutex.Unlock()
		}

		return networkAuth{}, err
	}

	credential.auth = auth
	credential.loaded = true

	return auth, nil
}

func oauthFresh(auth networkAuth) bool {
	return auth.Access != "" && auth.Expires > time.Now().Add(oauthRefreshMargin).UnixMilli()
}

func validOAuthAuth(auth networkAuth) bool {
	return auth.Type == "oauth" && validCredentialToken(auth.Refresh) && (auth.Access == "" || validCredentialToken(auth.Access)) && auth.Expires >= 0 && (auth.AccountID == "" || validCredentialToken(auth.AccountID))
}

func oauthAccountID(token string) string {
	_, remainder, found := strings.Cut(token, ".")
	if !found {
		return ""
	}

	payload, _, found := strings.Cut(remainder, ".")
	if !found || len(payload) > 16384 {
		return ""
	}

	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ""
	}

	var claims oauthClaims

	err = json.Unmarshal(data, &claims)
	if err != nil {
		return ""
	}

	account := claims.AccountID
	if account == "" {
		account = claims.Authentication.AccountID
	}

	if account == "" && len(claims.Organizations) > 0 {
		account = claims.Organizations[0].ID
	}

	// This is an account selector from the host's token, never proof of upstream identity.
	if !validCredentialToken(account) {
		return ""
	}

	return account
}

func oauthPublicError(err error) string {
	failure, known := errors.AsType[oauthFailure](err)
	if known {
		return failure.Error()
	}

	if errors.Is(err, errNetworkDenied) {
		return "host OAuth refresh denied by network policy (including refresh DNS)"
	}

	return "host OAuth authorization unavailable; check host login, refresh connectivity and credential storage"
}
