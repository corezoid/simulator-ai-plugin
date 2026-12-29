package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// The account service issues access tokens that live about an hour, together
// with a refresh token that lives for weeks. LoadFresh renews the first with the
// second, so the browser login is needed only when the sign-in itself has ended
// (the user signed out, or the refresh token expired).

// Where `login` keeps the refresh token in .env. The names are prefixed for the
// same reason as APISecretEnv: the server inherits the host's environment, and an
// unrelated REFRESH_TOKEN there must not be sent to the account service.
const (
	refreshTokenEnv = "SIMULATOR_REFRESH_TOKEN" // #nosec G101 — the variable's name, not a credential
	// refreshAccountEnv is the account service that issued the refresh token. It
	// is the only one the token is sent to, whatever ACCOUNT_URL says by then.
	refreshAccountEnv = "SIMULATOR_REFRESH_ACCOUNT_URL"
	// refreshClientEnv is the OAuth client the token was issued to.
	refreshClientEnv = "SIMULATOR_REFRESH_CLIENT_ID"
)

const (
	// refreshSkew is how long before its expiry a token is renewed: an engine
	// tool keeps the token it started with, and some run for minutes.
	refreshSkew = 5 * time.Minute
	// refreshTimeout bounds the renewal, which a tool call waits for.
	refreshTimeout = 15 * time.Second
)

// ErrNotAuthenticated means there is nothing to authenticate with and only the
// `login` tool can help: no token, or a session that has ended.
var ErrNotAuthenticated = errors.New("not authenticated — run the `login` tool first")

// errRefreshRejected is the account service saying that the refresh token is no
// longer good. Unlike a network error or a 5xx, retrying cannot help.
var errRefreshRejected = errors.New("the account service ended this session")

// refreshMu makes concurrent tool calls share one renewal, and guards the rest.
// Another process may renew at the same time, which is harmless: the refresh
// token does not change when it is used, and earlier access tokens stay valid.
var (
	refreshMu sync.Mutex
	// rejectedRefreshToken is the last refresh token the account service refused,
	// so a dead session costs one request and not one per tool call.
	rejectedRefreshToken string
	// lastRefreshErr is how the last renewal failed and when: a call that was
	// waiting meanwhile takes this answer instead of waiting for an unreachable
	// server once more.
	lastRefreshErr   error
	lastRefreshErrAt time.Time
)

// LoadFresh returns credentials that can be sent now, renewing an access token
// that has expired or is about to. The error is ErrNotAuthenticated when the user
// has to log in, and another one when the renewal may succeed if retried.
func LoadFresh() (*Credentials, error) {
	creds, err := Load()
	if err != nil {
		return nil, err
	}
	var refreshErr error
	if needsRefresh(creds) {
		creds, refreshErr = refresh()
	}
	switch {
	case !IsExpired(creds): // a token inside refreshSkew works, renewed or not
		return creds, nil
	case refreshErr != nil && !errors.Is(refreshErr, errRefreshRejected):
		return nil, fmt.Errorf("the access token has expired and could not be renewed: %w — retry; "+
			"if it keeps failing, run the `login` tool", refreshErr)
	default:
		return nil, ErrNotAuthenticated
	}
}

// needsRefresh reports whether creds should be renewed now. An API key has no
// refresh token, and an ACCESS_TOKEN set by hand has no known expiry.
func needsRefresh(creds *Credentials) bool {
	return creds != nil && creds.RefreshToken != "" && creds.AccountURL != "" &&
		!creds.ExpiresAt.IsZero() && time.Now().Add(refreshSkew).After(creds.ExpiresAt)
}

// refresh renews the credentials in use and returns them as they are afterwards,
// also when it fails.
//
// The renewed access token stays in this process: the refresh token in .env does
// not change, and it is all the next start needs. So several servers sharing one
// .env do not rewrite it every hour under each other, or under the user's editor.
func refresh() (*Credentials, error) {
	waitingSince := time.Now()
	refreshMu.Lock()
	defer refreshMu.Unlock()

	creds, _ := Load()
	if !needsRefresh(creds) {
		return creds, nil // renewed while this call was waiting
	}
	if creds.RefreshToken == rejectedRefreshToken {
		return creds, errRefreshRejected
	}
	if lastRefreshErr != nil && lastRefreshErrAt.After(waitingSince) {
		return creds, lastRefreshErr
	}

	renewed, err := requestRefresh(creds)
	if err == nil && !sameUser(creds.AccessToken, renewed.AccessToken) {
		// ACCESS_TOKEN was replaced by hand after the login the refresh token is from
		err = errRefreshRejected
	}
	lastRefreshErr, lastRefreshErrAt = err, time.Now()
	if err != nil {
		if errors.Is(err, errRefreshRejected) {
			rejectedRefreshToken = creds.RefreshToken
		}
		return creds, err
	}

	envMu.Lock()
	defer envMu.Unlock()
	// A login or set-environment that finished meanwhile wins.
	if os.Getenv(refreshTokenEnv) != creds.RefreshToken {
		return load(), nil
	}
	if renewed.RefreshToken != creds.RefreshToken {
		if err := updateEnvFile(envFilePath(), refreshTokenEnv, renewed.RefreshToken); err != nil {
			log.Printf("auth: could not save the new refresh token, the next start will need a login: %v", err)
		}
	}
	setCredentialEnv(renewed)
	return renewed, nil
}

// sameUser reports whether two JWTs name the same user; one that names none
// matches any.
func sameUser(a, b string) bool {
	subA, subB := parseJWTClaims(a).Sub, parseJWTClaims(b).Sub
	return subA == "" || subB == "" || subA == subB
}

// requestRefresh exchanges the refresh token of creds for a new access token at
// the account service that issued it. Errors never carry the response body, which
// may hold tokens.
func requestRefresh(creds *Credentials) (*Credentials, error) {
	clientID := creds.ClientID
	if clientID == "" {
		clientID = DefaultClientID
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {creds.RefreshToken},
	}
	ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(creds.AccountURL, "/")+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build the token refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token refresh request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read the token refresh response: %w", err)
	}

	var tr tokenResponse
	jsonErr := json.Unmarshal(body, &tr)
	switch {
	case tr.Error == "invalid_grant":
		return nil, errRefreshRejected
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("token refresh: %s answered HTTP %d", creds.AccountURL, resp.StatusCode)
	case jsonErr != nil:
		return nil, fmt.Errorf("token refresh: %s answered with something other than JSON", creds.AccountURL)
	case tr.SimulatorToken == "":
		return nil, fmt.Errorf("token refresh: no token in the response of %s", creds.AccountURL)
	}
	renewed := tr.credentials()
	renewed.AccountURL, renewed.ClientID = creds.AccountURL, creds.ClientID
	if renewed.RefreshToken == "" {
		renewed.RefreshToken = creds.RefreshToken
	}
	return renewed, nil
}
