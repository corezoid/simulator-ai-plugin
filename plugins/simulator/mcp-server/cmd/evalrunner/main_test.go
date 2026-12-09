package main

import (
	"strings"
	"testing"
)

// TestFailedArgChecksAnyOf covers the anyOf group: it holds when one
// alternative's tool was called and its assertions pass, and names every
// alternative's shortfall otherwise.
func TestFailedArgChecksAnyOf(t *testing.T) {
	// The "edge is drawn on the layer" group used by the graph-building scenarios.
	drawn := []argCheck{{AnyOf: []argCheck{
		{Tool: "pushGraphFile"},
		{Tool: "massLink", MustContain: []string{`"layerId"`}},
		{Tool: "manageLayerActors", MustContain: []string{`"type":"edge"`, "laIdSource", "laIdTarget"}},
	}}}
	cases := []struct {
		name     string
		args     map[string]string
		wantFail string // substring of the failure; "" = passes
	}{
		{"file push", map[string]string{"pushGraphFile": `{"layerId":"l"}`}, ""},
		{"massLink with layerId", map[string]string{"massLink": `{"layerId":"l","links":[]}`}, ""},
		{"edge placed by hand with both laIds", map[string]string{
			"massLink":          `{"links":[]}`,
			"manageLayerActors": `{"items":[{"action":"create","data":{"id":"e","laIdSource":1,"laIdTarget":2,"type":"edge"}}]}`,
		}, ""},
		{"links created but never placed", map[string]string{"createActor": `{}`, "massLink": `{"links":[]}`},
			`massLink missing "\"layerId\""`},
		{"only nodes placed", map[string]string{
			"massLink":          `{"links":[]}`,
			"manageLayerActors": `{"items":[{"action":"create","data":{"id":"a","type":"node"}}]}`,
		}, `manageLayerActors missing "\"type\":\"edge\""`},
		{"edge placed without laIds", map[string]string{
			"manageLayerActors": `{"items":[{"action":"create","data":{"id":"e","type":"edge"}}]}`,
		}, `manageLayerActors missing "laIdSource"`},
		{"nothing relevant called", map[string]string{"createActor": `{}`}, "pushGraphFile not called"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fails := failedArgChecks(drawn, tc.args)
			if tc.wantFail == "" {
				if len(fails) != 0 {
					t.Errorf("unexpected failures: %v", fails)
				}
				return
			}
			if len(fails) != 1 || !strings.Contains(fails[0], tc.wantFail) {
				t.Errorf("failures = %v, want one containing %q", fails, tc.wantFail)
			}
		})
	}
}
