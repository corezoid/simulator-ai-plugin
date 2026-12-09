package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// evalScenario is one natural-language task and the tool sequence a correct run
// is expected to use (at minimum). argChecks optionally assert on the JSON
// arguments the model passed to a tool (substring match over canonical-compact
// args) — used to verify data shapes, not just that a tool was reached.
type evalScenario struct {
	Name         string     `json:"name"`
	Prompt       string     `json:"prompt"`
	Tools        []string   `json:"tools"`
	DryOnlyTools []string   `json:"dryOnlyTools,omitempty"`
	ArgChecks    []argCheck `json:"argChecks,omitempty"`
}

type argCheck struct {
	Tool           string     `json:"tool"`
	MustContain    []string   `json:"mustContain,omitempty"`
	MustNotContain []string   `json:"mustNotContain,omitempty"`
	MustMatch      []string   `json:"mustMatch,omitempty"`
	AnyOf          []argCheck `json:"anyOf,omitempty"`
}

// knownToolNames is the full set of tool names the server registers: curated
// API operations + the engine tools + the auth helpers. Engine/auth names are
// listed explicitly because they are registered outside allOps().
func knownToolNames() map[string]bool {
	m := map[string]bool{"login": true, "set-workspace": true}
	for _, op := range allOps() {
		m[op.Name] = true
	}
	for _, n := range []string{
		"pullGraphFile", "pushGraphFile", "getAllLayerPlacements",
		"compactGraphLayout", "pruneLongEdges", "createChart", "updateChart",
		"uploadActorPicture", "uploadActorPictureBulk",
		"buildLink", "getBbcodeTags", "readAttachment",
		"createSmartForm", "pullSmartForm", "pushSmartForm",
		"updateSmartFormEnv", "deploySmartForm", "listReleases",
		"diffReleases", "rollbackRelease", "getFileHistory",
		"getFileVersion", "rollbackFile", "listTrash", "restoreFromTrash",
	} {
		m[n] = true
	}
	return m
}

// TestEvalScenariosReferenceRealTools is the structural half of the eval harness:
// it guarantees every tool named in the golden scenarios actually exists in the
// registered tool set. If a tool is renamed or dropped, the affected scenario
// fails here — so the eval corpus can never drift away from the real surface.
//
// The behavioural half (drive a model through each prompt against a throwaway
// workspace and assert it issues at least these tools) runs with an LLM + a live
// server and is intentionally out of this unit test.
func TestEvalScenariosReferenceRealTools(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "eval-scenarios.json"))
	if err != nil {
		t.Fatalf("read eval scenarios: %v", err)
	}
	var scenarios []evalScenario
	if err := json.Unmarshal(data, &scenarios); err != nil {
		t.Fatalf("parse eval scenarios: %v", err)
	}
	if len(scenarios) == 0 {
		t.Fatal("no eval scenarios defined")
	}

	known := knownToolNames()
	for _, s := range scenarios {
		if len(s.Tools) == 0 {
			t.Errorf("scenario %q lists no tools", s.Name)
		}
		// A tools entry may be an any-of group "a|b" (see missingTools in
		// evalrunner) — every alternative must be a real tool. dryOnlyTools are
		// validated the same way.
		expected := map[string]bool{}
		for _, tool := range append(append([]string{}, s.Tools...), s.DryOnlyTools...) {
			for _, alt := range strings.Split(tool, "|") {
				alt = strings.TrimSpace(alt)
				if !known[alt] {
					t.Errorf("scenario %q references unknown tool %q", s.Name, alt)
				}
				expected[alt] = true
			}
		}
		for _, ac := range s.ArgChecks {
			// An anyOf group: each alternative names a real tool that some
			// `tools` entry allows. An alternative may be assertion-free — it
			// then only requires that its tool was called (e.g. pushGraphFile).
			if len(ac.AnyOf) > 0 {
				if ac.Tool != "" || len(ac.MustContain)+len(ac.MustNotContain)+len(ac.MustMatch) > 0 {
					t.Errorf("scenario %q: an anyOf argCheck must not also set tool/must* on itself", s.Name)
				}
				for _, alt := range ac.AnyOf {
					if !known[alt.Tool] {
						t.Errorf("scenario %q anyOf references unknown tool %q", s.Name, alt.Tool)
					}
					if !expected[alt.Tool] {
						t.Errorf("scenario %q anyOf tool %q is not listed in tools", s.Name, alt.Tool)
					}
					if len(alt.AnyOf) > 0 {
						t.Errorf("scenario %q: anyOf groups do not nest", s.Name)
					}
				}
				continue
			}
			if !known[ac.Tool] {
				t.Errorf("scenario %q argCheck references unknown tool %q", s.Name, ac.Tool)
			}
			if !expected[ac.Tool] {
				t.Errorf("scenario %q argChecks tool %q but does not list it in tools", s.Name, ac.Tool)
			}
			if len(ac.MustContain)+len(ac.MustNotContain)+len(ac.MustMatch) == 0 {
				t.Errorf("scenario %q argCheck for %q has no assertions (mustContain/mustNotContain/mustMatch)", s.Name, ac.Tool)
			}
		}
	}
}
