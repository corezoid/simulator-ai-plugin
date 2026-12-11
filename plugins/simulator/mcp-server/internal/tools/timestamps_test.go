package tools

import (
	"net/url"
	"testing"
)

// pong reads every from/to read bound as Unix MILLISECONDS; a value in seconds
// lands in January 1970 and a balance-on-a-date read silently returns 0. These tests assert what is actually sent: seconds become ms, ms
// pass unchanged, and an absent bound stays absent.

const (
	tsSeconds = float64(1767225599)    // 2025-12-31T23:59:59Z in seconds
	tsMillis  = float64(1767225599999) // 2025-12-31T23:59:59.999Z in ms
	tsSecToMs = "1767225599000"
)

func TestQueryTimestampsSecondsToMillis(t *testing.T) {
	const actor = "00000000-0000-4000-8000-0000000a0001"
	base := map[string]map[string]any{
		"getAccount":      {"accountId": "acc1"},
		"getAccounts":     {"actorId": actor},
		"getTransactions": {"actorId": actor, "currencyId": float64(1), "nameId": "n1"},
		"getCounters": {"accId": "WS", "items": []any{map[string]any{
			"formId": float64(1), "actorRef": "r1", "accountName": "Mileage", "currency": "km",
			"incomeType": "debit", "type": "counter",
		}}},
	}
	for name, req := range base {
		t.Run(name, func(t *testing.T) {
			cases := []struct {
				label            string
				from, to         any
				wantFrom, wantTo string // "" = must be absent
			}{
				{"seconds converted", tsSeconds - 86400, tsSeconds, "1767139199000", tsSecToMs},
				{"string seconds converted", "1767225599", nil, "1767225599000", ""},
				{"millis unchanged", tsMillis - 86400000, tsMillis, "1767139199999", "1767225599999"},
				{"to alone, from stays absent", nil, tsSeconds, "", tsSecToMs},
				{"both absent", nil, nil, "", ""},
			}
			for _, tc := range cases {
				args := map[string]any{}
				for k, v := range req {
					args[k] = v
				}
				if tc.from != nil {
					args["from"] = tc.from
				}
				if tc.to != nil {
					args["to"] = tc.to
				}
				c, rec := setup(t)
				res := call(t, c, opByName(t, name), args)
				if res.IsError {
					t.Fatalf("%s: unexpected error: %+v", tc.label, res.Content)
				}
				q, err := url.ParseQuery(rec.query)
				if err != nil {
					t.Fatalf("%s: bad query %q: %v", tc.label, rec.query, err)
				}
				for key, want := range map[string]string{"from": tc.wantFrom, "to": tc.wantTo} {
					got, present := q[key]
					switch {
					case want == "" && present:
						t.Errorf("%s: %s sent as %v, want absent (query %q)", tc.label, key, got, rec.query)
					case want != "" && (!present || got[0] != want):
						t.Errorf("%s: %s = %v, want %s (query %q)", tc.label, key, got, want, rec.query)
					}
				}
			}
		})
	}
}

// getAccounts chains the ms conversion after the limit default; both must apply.
func TestGetAccountsKeepsLimitDefaultWithTimestamps(t *testing.T) {
	c, rec := setup(t)
	call(t, c, opByName(t, "getAccounts"), map[string]any{
		"actorId": "00000000-0000-4000-8000-0000000a0001",
		"to":      tsSeconds,
	})
	q, _ := url.ParseQuery(rec.query)
	if q.Get("limit") != "100" || q.Get("to") != tsSecToMs {
		t.Errorf("query = %q, want limit=100 and to=%s", rec.query, tsSecToMs)
	}
}

func TestBodyTimestampsSecondsToMillis(t *testing.T) {
	cases := []struct {
		op       string
		base     map[string]any
		keys     []string
		required bool // the bounds are required: skip the "absent" case
	}{
		{"filterTransfers", map[string]any{"accId": "WS"}, []string{"from", "to"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			for _, in := range []struct {
				label string
				val   any
				want  float64 // 0 = must be absent
			}{
				{"seconds converted", tsSeconds, tsSeconds * 1000},
				{"millis unchanged", tsMillis, tsMillis},
				{"absent stays absent", nil, 0},
			} {
				if in.val == nil && tc.required {
					continue
				}
				args := map[string]any{}
				for k, v := range tc.base {
					args[k] = v
				}
				if in.val != nil {
					for _, k := range tc.keys {
						args[k] = in.val
					}
				}
				c, rec := setup(t)
				res := call(t, c, opByName(t, tc.op), args)
				if res.IsError {
					t.Fatalf("%s: unexpected error: %+v", in.label, res.Content)
				}
				body, _ := rec.body.(map[string]any)
				for _, k := range tc.keys {
					got, present := body[k]
					if in.want == 0 {
						if present {
							t.Errorf("%s: %s sent as %v, want absent", in.label, k, got)
						}
						continue
					}
					if got != in.want {
						t.Errorf("%s: %s = %v, want %v", in.label, k, got, in.want)
					}
				}
			}
		})
	}
}

// pong converts a seconds originalDate itself (helpers/accounts/originalDate.js),
// so createTransaction sends it exactly as given.
func TestCreateTransactionOriginalDateSentAsGiven(t *testing.T) {
	for _, v := range []float64{tsSeconds, tsMillis} {
		c, rec := setup(t)
		res := call(t, c, opByName(t, "createTransaction"), map[string]any{"accountId": "acc1", "amount": float64(10), "originalDate": v})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		body, _ := rec.body.(map[string]any)
		if body["originalDate"] != v {
			t.Errorf("originalDate = %v, want %v unchanged", body["originalDate"], v)
		}
	}
}
