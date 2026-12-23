package apiclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newBodyServer(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

// pong answers a posting on an account the new API serves with 409 and an
// errorCode; the agent must be told not to retry.
func TestLedgerRefusalHint(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string // substring of the hint; "" = no hint
	}{
		{"served by new api", 409,
			`{"statusCode":409,"errorCode":"ledger.servedByNewApi","accountId":"a1","nameId":"n1","message":"Account \"Salary\" is served by the new API"}`,
			"served by the new API (2.0)"},
		{"mixed backends", 409,
			`{"statusCode":409,"errorCode":"ledger.mixedBackends","names":[{"id":"n1","backend":"legacy"},{"id":"n2","backend":"simapi"}]}`,
			"do not retry, split or reroute"},
		{"other 409", 409, `{"statusCode":409,"message":"Account is locked"}`, ""},
		{"not json", 409, `conflict`, ""},
		{"same code, other status", 400, `{"errorCode":"ledger.servedByNewApi"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newBodyServer(tc.status, tc.body)
			defer srv.Close()
			c := New(srv.URL, "ws1", func() (string, error) { return "Bearer k", nil }, false)

			_, err := c.Do(context.Background(), "POST", "/transactions/a1", nil, map[string]any{"amount": 1})
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error = %T (%v), want *APIError", err, err)
			}
			if tc.want == "" {
				if apiErr.Hint != "" {
					t.Errorf("Hint = %q, want none", apiErr.Hint)
				}
				return
			}
			if !strings.Contains(apiErr.Hint, tc.want) || !strings.Contains(apiErr.Hint, "do not retry") {
				t.Errorf("Hint = %q, want it to contain %q and %q", apiErr.Hint, tc.want, "do not retry")
			}
			// The body (errorCode, accountId, nameId) still reaches the agent verbatim.
			if !strings.Contains(err.Error(), tc.body) {
				t.Errorf("error = %q, want the body kept", err)
			}
		})
	}
}

// An auth hint wins: a 409 never gets one, but the order must not drop it.
func TestLedgerHintDoesNotReplaceAuthHint(t *testing.T) {
	srv := newBodyServer(409, `{"errorCode":"ledger.servedByNewApi"}`)
	defer srv.Close()
	c := New(srv.URL, "ws1", func() (string, error) { return "Bearer k", nil }, false)
	c.AuthHint = func(int) string { return "auth advice" }
	_, err := c.Do(context.Background(), "POST", "/transfers/ws1", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Hint != "auth advice" {
		t.Fatalf("err = %v, want the auth hint kept", err)
	}
}
