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
// The token is stateless: nothing is stored. The key is drawn at random when
// the process starts, so a token is valid only in the process that issued it;
// a confirm that lands elsewhere is answered with a fresh dry run.

const tokenTTL = 10 * time.Minute

// timeNow is the clock; tests move it.
var timeNow = time.Now

var (
	tokenKeyOnce sync.Once
	tokenKey     []byte
)

func signingKey() []byte {
	tokenKeyOnce.Do(func() {
		tokenKey = make([]byte, 32)
		if _, err := rand.Read(tokenKey); err != nil {
			panic("shareGraph: no entropy for the confirm-token key: " + err.Error())
		}
	})
	return tokenKey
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

func sign(fp string, expires int64) string {
	mac := hmac.New(sha256.New, signingKey())
	mac.Write([]byte(strconv.FormatInt(expires, 10) + "|" + fp))
	return hex.EncodeToString(mac.Sum(nil))
}

func issueToken(fp string) string {
	expires := timeNow().Add(tokenTTL).Unix()
	return strconv.FormatInt(expires, 10) + "." + sign(fp, expires)
}

// checkToken returns "" when the token authorises the forecast, or the reason
// it does not.
func checkToken(token, fp string) string {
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
	if !hmac.Equal([]byte(mac), []byte(sign(fp, expires))) {
		return "the confirmToken does not match this share: the arguments differ from the dry run, or the graph, its owners or " +
			"the access on it changed since then, so the e-mail forecast is no longer the one that was shown."
	}
	return ""
}
