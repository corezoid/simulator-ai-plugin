package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
)

const (
	plLayer = "11111111-1111-1111-1111-111111111111"
	plA     = "aaaaaaaa-0000-0000-0000-00000000000a"
	plB     = "aaaaaaaa-0000-0000-0000-00000000000b"
	plC     = "aaaaaaaa-0000-0000-0000-00000000000c"
	plEdge  = "eeeeeeee-0000-0000-0000-000000000001"
	plEdge2 = "eeeeeeee-0000-0000-0000-000000000002"
)

// layerFake is a scriptable backend for the placement paths: which laIds each
// actor has on the layer, which edge placements exist, and what the link / manage
// routes answer. It records every request so a test can assert what was sent.
type layerFake struct {
	nodeLaIDs    map[string][]string // actor id → laIds on the layer
	edgeOnLayer  map[string]string   // edge id → JSON rows of its placements
	edges        map[string][2]string
	linkResp     string // POST /actors/link response
	massLinkResp string // POST /actors/mass_links response
	manageStatus int    // non-zero → the manage route fails with this status

	calls  []string // "METHOD path"
	manage []any    // decoded manage-layer bodies
	link   []any    // decoded link-create bodies
}

func (f *layerFake) client(t *testing.T) *apiclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body any
		_ = json.Unmarshal(raw, &body)
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		switch {
		case strings.Contains(r.URL.Path, "/edge_types/"):
			_, _ = w.Write([]byte(`{"data":[{"id":1,"name":"hierarchy"}]}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/graph_layers/exist/"):
			m, _ := body.(map[string]any)
			id, _ := m["id"].(string)
			if m["type"] == "edge" {
				_, _ = w.Write([]byte(`{"data":[` + f.edgeOnLayer[id] + `]}`))
				return
			}
			rows := make([]string, 0, len(f.nodeLaIDs[id]))
			for _, la := range f.nodeLaIDs[id] {
				// laId as a JSON number here; the tool must send it on as a string.
				rows = append(rows, `{"laId":`+la+`,"id":"`+id+`"}`)
			}
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `]}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/graph_layers/actors/"):
			f.manage = append(f.manage, body)
			if f.manageStatus != 0 {
				w.WriteHeader(f.manageStatus)
				_, _ = w.Write([]byte(`{"statusCode":400,"message":"Wrong edge"}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"nodesMap":[],"edgesMap":[]}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/link/"):
			f.link = append(f.link, body)
			_, _ = w.Write([]byte(f.linkResp))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/mass_links/"):
			f.link = append(f.link, body)
			_, _ = w.Write([]byte(f.massLinkResp))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/actors/link/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			e, ok := f.edges[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"statusCode":404,"message":"Edge not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"id":"` + id + `","source":"` + e[0] + `","target":"` + e[1] + `"}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	return apiclient.New(srv.URL, "WS", func() (string, error) { return "Simulator t", nil }, false)
}

func (f *layerFake) called(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func linkJSON(id, src, tgt string) string {
	return `{"id":"` + id + `","source":"` + src + `","target":"` + tgt + `","edgeTypeId":1}`
}

// TestCreateLinkWithoutLayerIDIsUnchanged pins the default behaviour: no
// layerId → one request, the backend response returned byte for byte.
func TestCreateLinkWithoutLayerIDIsUnchanged(t *testing.T) {
	const resp = `{"data": {"id":"e1",  "source":"s","target":"t"}}`
	for _, args := range []map[string]any{
		{"source": plA, "target": plB},
		{"source": plA, "target": plB, "layerId": ""}, // MCP Inspector's "unset"
	} {
		f := &layerFake{linkResp: resp}
		res := call(t, f.client(t), opByName(t, "createLink"), args)
		if got := resultText(t, res); got != resp {
			t.Errorf("result = %q, want the raw response %q", got, resp)
		}
		if f.called("POST /graph_layers/") != 0 {
			t.Errorf("no layer request expected without layerId, got %v", f.calls)
		}
		if body, _ := f.link[0].(map[string]any); body["layerId"] != nil {
			t.Errorf("layerId must never be sent to the link route: %v", body)
		}
	}

	f := &layerFake{massLinkResp: resp}
	res := call(t, f.client(t), opByName(t, "massLink"), map[string]any{"links": []any{map[string]any{"source": plA, "target": plB}}})
	if got := resultText(t, res); got != resp {
		t.Errorf("massLink result = %q, want the raw response", got)
	}
}

// TestCreateLinkLayerIDValidatedBeforeCreate: a bad layerId aborts before the
// link is created.
func TestCreateLinkLayerIDValidatedBeforeCreate(t *testing.T) {
	for _, op := range []string{"createLink", "massLink"} {
		f := &layerFake{}
		args := map[string]any{"source": plA, "target": plB, "layerId": "my-layer",
			"links": []any{map[string]any{"source": plA, "target": plB}}}
		res := call(t, f.client(t), opByName(t, op), args)
		if !res.IsError || !strings.Contains(resultText(t, res), "layerId must be a layer actor UUID") {
			t.Errorf("%s: want a layerId validation error, got %q", op, resultText(t, res))
		}
		if len(f.link) != 0 {
			t.Errorf("%s: link created despite the invalid layerId", op)
		}
	}
}

// TestCreateLinkPlacesEdge is the table for createLink's layerId branches.
func TestCreateLinkPlacesEdge(t *testing.T) {
	cases := []struct {
		name string
		fake layerFake

		wantPlaced       bool
		wantReason       string // substring
		wantSrc, wantTgt string // laIds of the manage item; "" = no manage call expected
	}{
		{
			name:       "both actors on the layer: placed with both laIds",
			fake:       layerFake{linkResp: `{"data":` + linkJSON(plEdge, plA, plB) + `}`, nodeLaIDs: map[string][]string{plA: {"11"}, plB: {"12"}}},
			wantPlaced: true, wantReason: reasonPlaced, wantSrc: "11", wantTgt: "12",
		},
		{
			name: "backend answers with the existing link inverted: laIds follow the response",
			fake: layerFake{linkResp: `{"error":false,"data":` + linkJSON(plEdge, plB, plA) + `}`,
				nodeLaIDs: map[string][]string{plA: {"11"}, plB: {"12"}}},
			wantPlaced: true, wantReason: reasonPlaced, wantSrc: "12", wantTgt: "11",
		},
		{
			name: "already placed between the same laIds: not placed again",
			fake: layerFake{linkResp: `{"data":` + linkJSON(plEdge, plA, plB) + `}`, nodeLaIDs: map[string][]string{plA: {"11"}, plB: {"12"}},
				edgeOnLayer: map[string]string{plEdge: `{"laId":5,"id":"` + plEdge + `","laIdSource":"11","laIdTarget":"12"}`}},
			wantPlaced: true, wantReason: "not placed again",
		},
		{
			name: "existing placement has NULL laIds (invisible): a drawn one is added",
			fake: layerFake{linkResp: `{"data":` + linkJSON(plEdge, plA, plB) + `}`, nodeLaIDs: map[string][]string{plA: {"11"}, plB: {"12"}},
				edgeOnLayer: map[string]string{plEdge: `{"laId":5,"id":"` + plEdge + `","laIdSource":null,"laIdTarget":null}`}},
			wantPlaced: true, wantReason: reasonPlaced, wantSrc: "11", wantTgt: "12",
		},
		{
			name:       "target not on the layer: link created, not placed",
			fake:       layerFake{linkResp: `{"data":` + linkJSON(plEdge, plA, plB) + `}`, nodeLaIDs: map[string][]string{plA: {"11"}}},
			wantPlaced: false, wantReason: "target actor " + plB + " is not on layer " + plLayer,
		},
		{
			name:       "source placed twice: ambiguous, not placed",
			fake:       layerFake{linkResp: `{"data":` + linkJSON(plEdge, plA, plB) + `}`, nodeLaIDs: map[string][]string{plA: {"11", "13"}, plB: {"12"}}},
			wantPlaced: false, wantReason: "placed 2 times on layer " + plLayer + " (laId 11, 13) — pass laIdSource explicitly",
		},
		{
			name: "layer refuses the placement: reported, call still succeeds",
			fake: layerFake{linkResp: `{"data":` + linkJSON(plEdge, plA, plB) + `}`, nodeLaIDs: map[string][]string{plA: {"11"}, plB: {"12"}},
				manageStatus: http.StatusBadRequest},
			wantPlaced: false, wantReason: "the link exists but the layer refused the placement", wantSrc: "11", wantTgt: "12",
		},
		{
			name:       "response without a link id",
			fake:       layerFake{linkResp: `{"ok":true}`},
			wantPlaced: false, wantReason: "carries no link id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fake
			res := call(t, f.client(t), opByName(t, "createLink"), map[string]any{"source": plA, "target": plB, "layerId": plLayer})
			if res.IsError {
				t.Fatalf("createLink must not fail once the link exists: %q", resultText(t, res))
			}
			var out struct {
				Data      json.RawMessage `json:"data"`
				LayerID   string          `json:"layerId"`
				Placement *linkPlacement  `json:"placement"`
			}
			if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil || out.Placement == nil {
				t.Fatalf("result has no placement: %q (%v)", resultText(t, res), err)
			}
			if out.LayerID != plLayer {
				t.Errorf("layerId = %q, want %q", out.LayerID, plLayer)
			}
			if out.Placement.Placed != tc.wantPlaced || !strings.Contains(out.Placement.Reason, tc.wantReason) {
				t.Errorf("placement = %+v, want placed=%v reason~%q", *out.Placement, tc.wantPlaced, tc.wantReason)
			}
			if tc.wantSrc == "" {
				if len(f.manage) != 0 {
					t.Fatalf("unexpected manage-layer call: %v", f.manage)
				}
				return
			}
			if len(f.manage) != 1 {
				t.Fatalf("manage-layer calls = %d, want 1", len(f.manage))
			}
			items, _ := f.manage[0].([]any)
			if len(items) != 1 {
				t.Fatalf("manage items = %v, want one", f.manage[0])
			}
			data, _ := items[0].(map[string]any)["data"].(map[string]any)
			if data["id"] != plEdge || data["type"] != "edge" || data["laIdSource"] != tc.wantSrc || data["laIdTarget"] != tc.wantTgt {
				t.Errorf("edge item = %v, want id %s laIdSource %q laIdTarget %q (strings)", data, plEdge, tc.wantSrc, tc.wantTgt)
			}
			if _, has := data["position"]; has {
				t.Errorf("edge item must not carry a position: %v", data)
			}
		})
	}
}

// TestMassLinkPlacesEdges: one manage request for all drawable links, a
// placement entry per link in order, and counts.
func TestMassLinkPlacesEdges(t *testing.T) {
	f := &layerFake{
		massLinkResp: `{"data":[` +
			`{"error":false,"data":` + linkJSON(plEdge, plA, plB) + `},` + // drawable
			`{"error":false,"data":` + linkJSON(plEdge2, plA, plC) + `},` + // C not on the layer
			`{"error":true,"errMsg":"Wrong source"},` + // refused by the backend
			`{"error":false,"data":` + linkJSON(plEdge, plA, plB) + `}` + // same edge again
			`]}`,
		nodeLaIDs: map[string][]string{plA: {"11"}, plB: {"12"}},
	}
	links := []any{}
	for i := 0; i < 4; i++ {
		links = append(links, map[string]any{"source": plA, "target": plB})
	}
	res := call(t, f.client(t), opByName(t, "massLink"), map[string]any{"links": links, "layerId": plLayer})
	if res.IsError {
		t.Fatalf("massLink failed: %q", resultText(t, res))
	}
	var out struct {
		Data           []json.RawMessage `json:"data"`
		Placements     []linkPlacement   `json:"placements"`
		PlacedCount    int               `json:"placedCount"`
		NotPlacedCount int               `json:"notPlacedCount"`
	}
	if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if len(out.Data) != 4 || len(out.Placements) != 4 {
		t.Fatalf("data=%d placements=%d, want 4/4", len(out.Data), len(out.Placements))
	}
	want := []struct {
		placed bool
		reason string
	}{
		{true, reasonPlaced},
		{false, "target actor " + plC + " is not on layer"},
		{false, "link not created: Wrong source"},
		{true, reasonSameCall},
	}
	for i, w := range want {
		if p := out.Placements[i]; p.Placed != w.placed || !strings.Contains(p.Reason, w.reason) {
			t.Errorf("placements[%d] = %+v, want placed=%v reason~%q", i, p, w.placed, w.reason)
		}
	}
	if out.PlacedCount != 2 || out.NotPlacedCount != 2 {
		t.Errorf("placedCount=%d notPlacedCount=%d, want 2/2", out.PlacedCount, out.NotPlacedCount)
	}
	if len(f.manage) != 1 {
		t.Fatalf("manage-layer calls = %d, want 1 batch", len(f.manage))
	}
	if items, _ := f.manage[0].([]any); len(items) != 1 {
		t.Errorf("manage items = %v, want exactly one edge (no duplicate line)", f.manage[0])
	}
	// The layer is asked once per actor, not once per link.
	if n := f.called("POST /graph_layers/exist/"); n != 4 { // A, B, C nodes + edge1 placement check
		t.Errorf("exist lookups = %d, want 4 (cached per actor)", n)
	}
}

// TestManageLayerActorsResolvesEdgeLaIDs: an edge "create" never reaches the
// backend without both laIds.
func TestManageLayerActorsResolvesEdgeLaIDs(t *testing.T) {
	edge := func(extra map[string]any) map[string]any {
		data := map[string]any{"id": plEdge, "type": "edge"}
		for k, v := range extra {
			data[k] = v
		}
		return map[string]any{"action": "create", "data": data}
	}
	node := func(id string) map[string]any {
		return map[string]any{"action": "create", "data": map[string]any{"id": id, "type": "node", "position": map[string]any{"x": float64(0), "y": float64(0)}}}
	}
	onLayer := map[string][]string{plA: {"11"}, plB: {"12"}}
	edges := map[string][2]string{plEdge: {plA, plB}}

	cases := []struct {
		name  string
		fake  layerFake
		items []any

		wantErr          string // substring; "" = forwarded
		wantSrc, wantTgt any
		wantLookups      int // GET /actors/link + exist calls
	}{
		{
			name: "both laIds omitted: resolved from the layer", fake: layerFake{nodeLaIDs: onLayer, edges: edges},
			items: []any{edge(nil)}, wantSrc: "11", wantTgt: "12", wantLookups: 3,
		},
		{
			name: "only laIdTarget omitted: the given one is kept", fake: layerFake{nodeLaIDs: onLayer, edges: edges},
			items: []any{edge(map[string]any{"laIdSource": "99"})}, wantSrc: "99", wantTgt: "12", wantLookups: 2,
		},
		{
			name: "both given: forwarded untouched, no lookups", fake: layerFake{},
			items: []any{edge(map[string]any{"laIdSource": float64(7), "laIdTarget": "8"})}, wantSrc: float64(7), wantTgt: "8",
		},
		{
			name: "endpoint not on the layer: rejected", fake: layerFake{nodeLaIDs: map[string][]string{plA: {"11"}}, edges: edges},
			items:   []any{edge(nil)},
			wantErr: "items[0]: edge " + plEdge + " is only drawn when placed with laIdTarget: target actor " + plB + " is not on layer " + plLayer,
		},
		{
			name: "endpoint placed twice: rejected with the laIds to choose from", fake: layerFake{nodeLaIDs: map[string][]string{plA: {"11", "13"}, plB: {"12"}}, edges: edges},
			items:   []any{edge(nil)},
			wantErr: "source actor " + plA + " is placed 2 times on layer " + plLayer + " (laId 11, 13) — pass laIdSource explicitly",
		},
		{
			name: "node and its edge in one call: nodes first", fake: layerFake{nodeLaIDs: map[string][]string{plB: {"12"}}, edges: edges},
			items:   []any{node(plA), edge(nil)},
			wantErr: "items[1]: edge " + plEdge + " cannot be placed in the same call as its source node " + plA,
		},
		{
			name: "unknown edge id: rejected", fake: layerFake{nodeLaIDs: onLayer},
			items:   []any{edge(nil)},
			wantErr: "is only drawn when placed with laIdSource and laIdTarget, and they could not be resolved",
		},
		{
			name: "nodes and deletes pass through without lookups", fake: layerFake{},
			items: []any{node(plA), map[string]any{"action": "delete", "data": map[string]any{"id": plEdge, "type": "edge", "laId": float64(5)}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fake
			res := call(t, f.client(t), opByName(t, "manageLayerActors"), map[string]any{"actorId": plLayer, "items": tc.items})
			if tc.wantErr != "" {
				if !res.IsError || !strings.Contains(resultText(t, res), tc.wantErr) {
					t.Fatalf("want error ~%q, got (isError=%v) %q", tc.wantErr, res.IsError, resultText(t, res))
				}
				if len(f.manage) != 0 {
					t.Errorf("a rejected call must send nothing to the layer, got %v", f.manage)
				}
				return
			}
			if res.IsError {
				t.Fatalf("unexpected error: %q", resultText(t, res))
			}
			if len(f.manage) != 1 {
				t.Fatalf("manage-layer calls = %d, want 1", len(f.manage))
			}
			if got := f.called("GET /actors/link/") + f.called("POST /graph_layers/exist/"); got != tc.wantLookups {
				t.Errorf("lookups = %d, want %d (%v)", got, tc.wantLookups, f.calls)
			}
			for _, raw := range f.manage[0].([]any) {
				data, _ := raw.(map[string]any)["data"].(map[string]any)
				if data["type"] != "edge" || raw.(map[string]any)["action"] != "create" {
					continue
				}
				if data["laIdSource"] != tc.wantSrc || data["laIdTarget"] != tc.wantTgt {
					t.Errorf("edge forwarded with laIdSource=%v laIdTarget=%v, want %v / %v", data["laIdSource"], data["laIdTarget"], tc.wantSrc, tc.wantTgt)
				}
			}
		})
	}
}

// TestFinishHookRunsOnlyOnSuccess: a failed request is reported as the error it
// is — Finish must not turn it into a success body.
func TestFinishHookRunsOnlyOnSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"statusCode":400,"message":"nope"}`))
	}))
	t.Cleanup(srv.Close)
	c := apiclient.New(srv.URL, "WS", func() (string, error) { return "Simulator t", nil }, false)
	ran := false
	op := Operation{Name: "x", Method: "POST", Path: "/x",
		Finish: func(_ context.Context, _ map[string]any, _ *apiclient.Client, resp []byte) []byte {
			ran = true
			return resp
		}}
	if res := call(t, c, op, map[string]any{}); !res.IsError || ran {
		t.Errorf("isError=%v finishRan=%v, want true/false", res.IsError, ran)
	}
}

func TestLaIDString(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{float64(12), "12"}, {"12", "12"}, {" 7 ", "7"}, {12, "12"},
		{nil, ""}, {"", ""}, {float64(0), ""}, {"0", ""}, {true, ""},
	}
	for _, tc := range cases {
		if got := laIDString(tc.in); got != tc.want {
			t.Errorf("laIDString(%#v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
