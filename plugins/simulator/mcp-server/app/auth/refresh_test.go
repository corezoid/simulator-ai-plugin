package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testJWT(sub string, iat, exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256"}`)) + "." +
		enc([]byte(fmt.Sprintf(`{"sub":%q,"iat":%d,"exp":%d}`, sub, iat.Unix(), exp.Unix()))) + ".sig"
}

func freshJWT(sub string) string { return testJWT(sub, time.Now(), time.Now().Add(time.Hour)) }

func issues(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok", "simulator_token": token, "refresh_token": "rtn_1"})
	}
}

func rejects(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"result":"error","error":"invalid_grant"}`))
}

// login saves a session whose access token expires in ttl, issued by an account
// service that answers /oauth2/token with answer.
func login(t *testing.T, ttl time.Duration, answer http.HandlerFunc) (dir string, calls *atomic.Int32) {
	t.Helper()
	calls = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/oauth2/token" || r.FormValue("grant_type") != "refresh_token" ||
			r.FormValue("refresh_token") != "rtn_1" || r.FormValue("client_id") != "client" {
			t.Errorf("unexpected refresh request: %s %v", r.URL.Path, r.Form)
		}
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	dir = isolateEnv(t)
	refreshMu.Lock()
	rejectedRefreshToken, lastRefreshErr = "", nil
	refreshMu.Unlock()
	if err := Save(&Credentials{
		AccessToken: testJWT("7", time.Now().Add(ttl-time.Hour), time.Now().Add(ttl)), ExpiresAt: time.Now().Add(ttl),
		RefreshToken: "rtn_1", AccountURL: srv.URL, ClientID: "client",
	}); err != nil {
		t.Fatal(err)
	}
	return dir, calls
}

func readEnv(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLoadFreshRenewsBeforeAndAfterExpiry(t *testing.T) {
	for _, ttl := range []time.Duration{-time.Hour, refreshSkew / 2} {
		fresh := freshJWT("7")
		dir, calls := login(t, ttl, issues(fresh))
		before := readEnv(t, dir)
		for range 2 {
			creds, err := LoadFresh()
			if err != nil {
				t.Fatal(err)
			}
			if creds.AccessToken != fresh || creds.TokenType != TokenTypeSimulator || time.Until(creds.ExpiresAt) < 50*time.Minute {
				t.Errorf("ttl %s: credentials were not renewed: %+v", ttl, creds)
			}
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("ttl %s: %d refresh requests, want 1", ttl, n)
		}
		if after := readEnv(t, dir); after != before {
			t.Errorf("a renewal rewrote .env:\n%s", after)
		}
	}
}

func TestLoadFreshLeavesOtherCredentialsAlone(t *testing.T) {
	_, calls := login(t, time.Hour, rejects)
	if _, err := LoadFresh(); err != nil {
		t.Errorf("a valid token: %v", err)
	}
	t.Setenv("ACCESS_TOKEN_EXPIRES_AT", "")
	if _, err := LoadFresh(); err != nil {
		t.Errorf("a token with no known expiry: %v", err)
	}
	t.Setenv("ACCESS_TOKEN_EXPIRES_AT", time.Now().Add(-time.Hour).Format(time.RFC3339))
	t.Setenv(APISecretEnv, "wsk_key")
	if creds, err := LoadFresh(); err != nil || creds.AccessToken != "wsk_key" {
		t.Errorf("API key: %+v, %v", creds, err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d refresh requests, want none", n)
	}
}

func TestLoadFreshConcurrentCallsShareOneRequest(t *testing.T) {
	_, calls := login(t, -time.Minute, issues(freshJWT("7")))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := LoadFresh(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("%d refresh requests, want 1", n)
	}
}

func TestLoadFreshRejectedAsksForLoginOnce(t *testing.T) {
	_, calls := login(t, -time.Minute, rejects)
	for range 3 {
		if _, err := LoadFresh(); !errors.Is(err, ErrNotAuthenticated) {
			t.Fatalf("err = %v, want ErrNotAuthenticated", err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("a dead session was tried %d times, want 1", n)
	}
}

func TestLoadFreshOutageIsNotALogout(t *testing.T) {
	down := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("SECRET"))
	}
	login(t, -time.Minute, down)
	_, err := LoadFresh()
	if err == nil || errors.Is(err, ErrNotAuthenticated) || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "rtn_1") {
		t.Errorf("err = %v, want one that asks to retry and carries no response body or token", err)
	}
	login(t, refreshSkew/2, down)
	if _, err := LoadFresh(); err != nil {
		t.Errorf("a valid token was refused during an outage: %v", err)
	}
}

// ACCESS_TOKEN replaced by hand must not turn into the user who logged in before.
func TestLoadFreshNeverSwitchesUser(t *testing.T) {
	login(t, -time.Minute, issues(freshJWT("8")))
	if _, err := LoadFresh(); !errors.Is(err, ErrNotAuthenticated) {
		t.Errorf("err = %v, want ErrNotAuthenticated", err)
	}
}

func TestLoadFreshDoesNotUndoSetEnvironment(t *testing.T) {
	login(t, -time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if err := Delete(); err != nil {
			t.Error(err)
		}
		issues(freshJWT("7"))(w, r)
	})
	if _, err := LoadFresh(); !errors.Is(err, ErrNotAuthenticated) {
		t.Errorf("err = %v, want ErrNotAuthenticated", err)
	}
}

func TestSaveAndDeleteDropTheOldRefreshToken(t *testing.T) {
	dir, _ := login(t, time.Hour, rejects)
	if env := readEnv(t, dir); !strings.Contains(env, refreshTokenEnv+"=rtn_1") {
		t.Fatalf("login did not store the refresh token:\n%s", env)
	}
	if err := Save(&Credentials{AccessToken: "other"}); err != nil {
		t.Fatal(err)
	}
	if env := readEnv(t, dir); strings.Contains(env, "SIMULATOR_REFRESH") || os.Getenv(refreshTokenEnv) != "" {
		t.Errorf("a login without a refresh token kept the old one:\n%s", env)
	}
	dir, _ = login(t, time.Hour, rejects)
	if err := Delete(); err != nil {
		t.Fatal(err)
	}
	if env := readEnv(t, dir); strings.Contains(env, "SIMULATOR_REFRESH") || os.Getenv(refreshTokenEnv) != "" {
		t.Errorf("Delete left the refresh token:\n%s", env)
	}
}

func TestExchangeCodeKeepsTheRefreshToken(t *testing.T) {
	srv := httptest.NewServer(issues(freshJWT("7")))
	defer srv.Close()
	creds, err := exchangeCode(srv.URL+"/oauth2/token", "client", "code", "verifier", "http://localhost/callback")
	if err != nil {
		t.Fatal(err)
	}
	if creds.RefreshToken != "rtn_1" || creds.AccountURL != srv.URL || creds.ClientID != "client" {
		t.Errorf("credentials = %+v", creds)
	}
}

// The expiry follows this machine's clock, whichever way it is off.
func TestJWTExpiryClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{0, 10 * time.Minute, -10 * time.Minute} {
		serverNow := time.Now().Add(skew)
		if got := time.Until(jwtExpiry(testJWT("7", serverNow, serverNow.Add(time.Hour)))); got < 59*time.Minute || got > 61*time.Minute {
			t.Errorf("clock off by %s: the token expires in %s, want about an hour", skew, got)
		}
	}
}
