package access

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A confirm token ties confirm=true to a dry run. It is an HMAC over what the
// dry run showed — root, grantee, privileges, the e-mail forecast per owner —
// plus an expiry. confirm=true recomputes the forecast and writes only when the
// token matches it, so the write is always preceded by a dry run of the same
// share, and a graph that changed in between (an actor added, an owner changed)
// sends the model back to a fresh dry run instead of e-mailing people it did
// not report.
//
// The token is stateless: nothing is stored. Its key is derived from what
// identifies the caller to the backend — the credential sent with the request,
// the API base URL and the workspace — so any server process acting for the
// same caller checks it the same way (another replica of a hosted deployment,
// or a host that starts a fresh process per call), and it is worthless to any
// other caller, workspace or environment. The key never leaves the process: it
// is not logged and not returned, and the token carries only the HMAC.

const tokenTTL = 10 * time.Minute

// tokenKeyContext separates this key from any other use of the same inputs.
const tokenKeyContext = "simulator-mcp/shareGraph/confirm-token/v1"

// timeNow is the clock; tests move it.
var timeNow = time.Now

var (
	tokenKeyOnce sync.Once
	tokenKey     []byte
)

// processKey is the fallback when no credential is at hand: drawn at random
// once per process, so such a token is valid only in the process that issued
// it. The tool does not get this far without a credential (EnsureAuth runs
// first), so this is a safety net, not a mode.
func processKey() []byte {
	tokenKeyOnce.Do(func() {
		tokenKey = make([]byte, 32)
		if _, err := rand.Read(tokenKey); err != nil {
			panic("shareGraph: no entropy for the confirm-token key: " + err.Error())
		}
	})
	return tokenKey
}

// tokenKeyFor derives the signing key for one caller: SHA-256 over the
// Authorization value sent to the backend, the API base URL and the workspace
// id. The fields are length-prefixed so no two different triples hash alike.
func tokenKeyFor(credential, apiBase, accID string) []byte {
	if strings.TrimSpace(credential) == "" {
		return processKey()
	}
	h := sha256.New()
	for _, part := range []string{tokenKeyContext, credential, strings.TrimRight(apiBase, "/"), strings.ToLower(accID)} {
		fmt.Fprintf(h, "%d:", len(part))
		h.Write([]byte(part))
	}
	return h.Sum(nil)
}

// fingerprint is the canonical text of a forecast. Two dry runs have the same
// fingerprint exactly when they promise the same share with the same e-mails.
func fingerprint(p *params, est *emailEstimate, objects int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "v1|%s|u%d|g%d|m%d|%t%t%t|n%d|t%d", strings.ToLower(p.RootID), p.Grantee.UserID, p.Grantee.GroupID,
		p.Role.Manager, p.Privs.View, p.Privs.Modify, p.Privs.Remove, objects, est.Total)
	for _, oc := range est.ByOwner { // already sorted by estimate
		fmt.Fprintf(&b, "|%d:%t:%d", oc.OwnerID, oc.Unknown, oc.Count)
	}
	return b.String()
}

func sign(key []byte, fp string, expires int64) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(strconv.FormatInt(expires, 10) + "|" + fp))
	return hex.EncodeToString(mac.Sum(nil))
}

func issueToken(key []byte, fp string) string {
	expires := timeNow().Add(tokenTTL).Unix()
	return strconv.FormatInt(expires, 10) + "." + sign(key, fp, expires)
}

// checkToken returns "" when the token authorises the forecast, or the reason
// it does not.
func checkToken(key []byte, token, fp string) string {
	if strings.TrimSpace(token) == "" {
		return "confirm=true needs the confirmToken of a dry run: run shareGraph with confirm=false first and show its result to the user."
	}
	exp, mac, ok := strings.Cut(strings.TrimSpace(token), ".")
	expires, err := strconv.ParseInt(exp, 10, 64)
	if !ok || err != nil {
		return "the confirmToken is not one this server issued."
	}
	if timeNow().Unix() > expires {
		return "the confirmToken has expired (it is valid for 10 minutes)."
	}
	if !hmac.Equal([]byte(mac), []byte(sign(key, fp, expires))) {
		return "the confirmToken does not match this share: the arguments differ from the dry run, or the graph, its owners or " +
			"the access on it changed since then, so the e-mail forecast is no longer the one that was shown " +
			"(a token is also bound to the login, workspace and environment it was issued for)."
	}
	return ""
}
