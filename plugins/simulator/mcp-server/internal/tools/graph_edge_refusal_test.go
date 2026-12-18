package tools

import (
	"reflect"
	"strings"
	"testing"
)

// An edge create without both node laIds is refused before any request is sent,
// and the error says where the laIds come from.
func TestManageLayerActorsRefusesEdgeWithoutLaIDs(t *testing.T) {
	cases := map[string]map[string]any{
		"none":           {"id": "E1", "type": "edge"},
		"no target":      {"id": "E1", "type": "edge", "laIdSource": float64(10)},
		"no source":      {"id": "E1", "type": "edge", "laIdTarget": "20"},
		"zero and empty": {"id": "E1", "type": "edge", "laIdSource": float64(0), "laIdTarget": ""},
		"not a number":   {"id": "E1", "type": "edge", "laIdSource": "abc", "laIdTarget": float64(20)},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			c, rec := setup(t)
			res := call(t, c, opByName(t, "manageLayerActors"), map[string]any{
				"actorId": "L1",
				"items": []any{
					map[string]any{"action": "create", "data": map[string]any{"id": "A1", "type": "node", "position": map[string]any{"x": 0.0, "y": 0.0}}},
					map[string]any{"action": "create", "data": data},
				},
			})
			if !res.IsError {
				t.Fatalf("want an error result, got %s", resultText(t, res))
			}
			msg := resultText(t, res)
			for _, want := range []string{"items[1]", "laIdSource and laIdTarget", "not drawn", "nodesMap", "getAllLayerPlacements"} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q does not mention %q", msg, want)
				}
			}
			if rec.path != "" {
				t.Errorf("a request was sent (%s %s); the refusal must come first", rec.method, rec.path)
			}
		})
	}
}

// Valid edge creates (numeric or string laIds), node items and deletes are sent
// exactly as given.
func TestManageLayerActorsPassesValidItemsUnchanged(t *testing.T) {
	items := []any{
		map[string]any{"action": "create", "data": map[string]any{"id": "A1", "type": "node", "position": map[string]any{"x": 0.0, "y": 0.0}}},
		map[string]any{"action": "create", "data": map[string]any{"id": "E1", "type": "edge", "laIdSource": float64(10), "laIdTarget": float64(20)}},
		map[string]any{"action": "create", "data": map[string]any{"id": "E2", "type": "edge", "laIdSource": "10", "laIdTarget": "30"}},
		map[string]any{"action": "delete", "data": map[string]any{"id": "E3", "type": "edge"}},
		map[string]any{"action": "delete", "data": map[string]any{"id": "A2", "type": "node", "laId": float64(7)}},
	}
	c, rec := setup(t)
	res := call(t, c, opByName(t, "manageLayerActors"), map[string]any{"actorId": "L1", "items": items})
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, res))
	}
	if rec.method != "POST" || rec.path != "/graph_layers/actors/L1" {
		t.Fatalf("request = %s %s, want POST /graph_layers/actors/L1", rec.method, rec.path)
	}
	if !reflect.DeepEqual(rec.body, items) {
		t.Errorf("body changed:\n got %#v\nwant %#v", rec.body, items)
	}
}
