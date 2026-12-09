package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/corezoid/simulator-ai-plugin/plugins/simulator/mcp-server/internal/apiclient"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	plLayer = "11111111-1111-1111-1111-111111111111"
	plA     = "aaaaaaaa-0000-0000-0000-00000000000a"
	plB     = "aaaaaaaa-0000-0000-0000-00000000000b"
	plC     = "aaaaaaaa-0000-0000-0000-00000000000c"
	plEdge  = "eeeeeeee-0000-0000-0000-000000000001"
	plEdge2 = "eeeeeeee-0000-0000-0000-000000000002"
)

// fakeEdgeRow is one edge placement on the fake layer; empty src/tgt = stored
// without la ids (NULL).
type fakeEdgeRow struct{ laID, src, tgt string }

func (r fakeEdgeRow) json(edgeID string) string {
	q := func(s string) string {
		if s == "" {
			return "null"
		}
		return `"` + s + `"`
	}
	return `{"laId":` + r.laID + `,"id":"` + edgeID + `","laIdSource":` + q(r.src) + `,"laIdTarget":` + q(r.tgt) + `}`
}

// layerFake is a scriptable backend for the placement paths: which laIds each
// actor has on the layer, which edge placements exist, and what the link / manage
// routes answer. It records every request so a test can assert what was sent.
type layerFake struct {
	nodeLaIDs    map[string][]string      // actor id → laIds on the layer
	edgeRows     map[string][]fakeEdgeRow // edge id → its placements
	edges        map[string][2]string     // edge id → source, target (GET /actors/link)
	linkResp     string                   // POST /actors/link response
	massLinkResp string                   // POST /actors/mass_links response
	manageFailOn int                      // n → the n-th manage request fails (1-based)
	linkGetCode  int                      // non-zero → GET /actors/link answers this status
	statsNodes   int                      // non-zero → overrides the node counter
	nextLaID     int                      // laId handed to the next node the manage route places

	pageOmit map[string]bool // actor ids the paginated node read skips (exist still knows them)

	mu     *sync.Mutex // set by client(); lookups run in parallel
	calls  []string    // "METHOD path"
	manage []any       // decoded manage-layer bodies
	link   []any       // decoded link-create bodies
}

func (f *layerFake) client(t *testing.T) *apiclient.Client {
	t.Helper()
	f.mu = &sync.Mutex{}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return apiclient.New(srv.URL, "WS", func() (string, error) { return "Simulator t", nil }, false)
}

func (f *layerFake) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	switch {
	case strings.Contains(r.URL.Path, "/edge_types/"):
		_, _ = w.Write([]byte(`{"data":[{"id":1,"name":"hierarchy"}]}`))
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/graph_layers/stats/"):
		nodes, edges := 0, 0
		for _, ids := range f.nodeLaIDs {
			nodes += len(ids)
		}
		for _, rows := range f.edgeRows {
			edges += len(rows)
		}
		if f.statsNodes != 0 {
			nodes = f.statsNodes
		}
		_, _ = fmt.Fprintf(w, `{"data":{"nodes":%d,"edges":%d}}`, nodes, edges)
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/graph_layers/paginated/"):
		var rows []string
		if r.URL.Query().Get("type") == "edges" {
			for id, placements := range f.edgeRows {
				for _, p := range placements {
					rows = append(rows, p.json(id))
				}
			}
		} else {
			for id, ids := range f.nodeLaIDs {
				if f.pageOmit[id] {
					continue
				}
				for _, la := range ids {
					rows = append(rows, `{"laId":`+la+`,"id":"`+id+`"}`)
				}
			}
		}
		// Map order differs between requests — like the backend's unstable page
		// order — so sort to keep the fake's pages consistent.
		sortStrings(rows)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if offset > len(rows) {
			offset = len(rows)
		}
		end := min(offset+limit, len(rows))
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows[offset:end], ",") + `]}`))
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/graph_layers/exist/"):
		m, _ := body.(map[string]any)
		id, _ := m["id"].(string)
		var rows []string
		if m["type"] == "edge" {
			for _, p := range f.edgeRows[id] {
				rows = append(rows, p.json(id))
			}
		} else {
			for _, la := range f.nodeLaIDs[id] {
				// laId as a JSON number here; the tool must send it on as a string.
				rows = append(rows, `{"laId":`+la+`,"id":"`+id+`"}`)
			}
		}
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `]}`))
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/graph_layers/actors/"):
		f.manage = append(f.manage, body)
		if f.manageFailOn == len(f.manage) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"statusCode":400,"message":"Wrong edge"}`))
			return
		}
		var nodes, edges []string
		items, _ := body.([]any)
		for _, it := range items {
			m, _ := it.(map[string]any)
			data, _ := m["data"].(map[string]any)
			if m["action"] != "create" {
				continue
			}
			id, _ := data["id"].(string)
			if data["type"] == "node" {
				if f.nextLaID == 0 {
					continue // a backend answer without nodesMap rows
				}
				nodes = append(nodes, fmt.Sprintf(`{"laId":"%d","actorId":%q,"position":{"x":0,"y":0}}`, f.nextLaID, id))
				f.nextLaID++
			} else {
				edges = append(edges, fmt.Sprintf(`{"laId":"900","edgeId":%q,"laIdSource":%q,"laIdTarget":%q}`, id, data["laIdSource"], data["laIdTarget"]))
			}
		}
		_, _ = w.Write([]byte(`{"data":{"nodesMap":[` + strings.Join(nodes, ",") + `],"edgesMap":[` + strings.Join(edges, ",") + `]}}`))
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/link/"):
		f.link = append(f.link, body)
		_, _ = w.Write([]byte(f.linkResp))
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/mass_links/"):
		f.link = append(f.link, body)
		_, _ = w.Write([]byte(f.massLinkResp))
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/actors/link/"):
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		e, ok := f.edges[id]
		switch {
		case f.linkGetCode != 0:
			w.WriteHeader(f.linkGetCode)
			_, _ = w.Write([]byte(`{"statusCode":` + strconv.Itoa(f.linkGetCode) + `,"message":"Access Denied"}`))
		case !ok:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"statusCode":404,"message":"Edge not found"}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"id":"` + id + `","source":"` + e[0] + `","target":"` + e[1] + `"}}`))
		}
	default:
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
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

// manageItems returns the items of the n-th manage request (0-based).
func (f *layerFake) manageItems(t *testing.T, n int) []map[string]any {
	t.Helper()
	if n >= len(f.manage) {
		t.Fatalf("manage request %d not sent (got %d)", n, len(f.manage))
	}
	raw, _ := f.manage[n].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		m, _ := it.(map[string]any)
		data, _ := m["data"].(map[string]any)
		flat := map[string]any{"action": m["action"]}
		for k, v := range data {
			flat[k] = v
		}
		out = append(out, flat)
	}
	return out
}

func linkJSON(id, src, tgt string) string {
	return `{"id":"` + id + `","source":"` + src + `","target":"` + tgt + `","edgeTypeId":1}`
}

func compact(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %q", s)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// TestCreateLinkWithoutLayerIDReportsNotDrawn: without layerId nothing is placed
// and no layer request is made, `data` is the backend's own, and the result says
// plainly that the link is not drawn — the model must not have to remember it.
func TestCreateLinkWithoutLayerIDReportsNotDrawn(t *testing.T) {
	const data = `{"id":"e1",  "source":"s","target":"t","privs":{"view":true}}`
	for _, args := range []map[string]any{
		{"source": plA, "target": plB},
		{"source": plA, "target": plB, "layerId": ""}, // MCP Inspector's "unset"
	} {
		f := &layerFake{linkResp: `{"data": ` + data + `}`}
		res := call(t, f.client(t), opByName(t, "createLink"), args)
		var out struct {
			Data      json.RawMessage `json:"data"`
			LayerID   *string         `json:"layerId"`
			Placement *linkPlacement  `json:"placement"`
		}
		if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
			t.Fatalf("parse %q: %v", resultText(t, res), err)
		}
		if compact(t, string(out.Data)) != compact(t, data) {
			t.Errorf("data = %s, want the backend's data unchanged %s", out.Data, data)
		}
		if out.Placement == nil || out.Placement.Placed || out.Placement.Reason != reasonNotRequested || out.Placement.EdgeID != "e1" {
			t.Errorf("placement = %+v, want placed:false with the not-drawn reason for e1", out.Placement)
		}
		if out.LayerID != nil {
			t.Errorf("layerId must not be reported when none was given")
		}
		if f.called("POST /graph_layers/")+f.called("GET /graph_layers/") != 0 {
			t.Errorf("no layer request expected without layerId, got %v", f.calls)
		}
		if body, _ := f.link[0].(map[string]any); body["layerId"] != nil {
			t.Errorf("layerId must never be sent to the link route: %v", body)
		}
	}

	f := &layerFake{massLinkResp: `{"data":[{"error":false,"data":` + linkJSON(plEdge, plA, plB) + `},{"error":true,"errMsg":"Wrong source"}]}`}
	res := call(t, f.client(t), opByName(t, "massLink"), map[string]any{"links": []any{
		map[string]any{"source": plA, "target": plB}, map[string]any{"source": "x", "target": plB}}})
	var out struct {
		Data           []json.RawMessage `json:"data"`
		Placements     []linkPlacement   `json:"placements"`
		PlacedCount    int               `json:"placedCount"`
		NotPlacedCount int               `json:"notPlacedCount"`
	}
	if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
		t.Fatalf("parse massLink result: %v", err)
	}
	if len(out.Data) != 2 || compact(t, string(out.Data[0])) != compact(t, `{"error":false,"data":`+linkJSON(plEdge, plA, plB)+`}`) {
		t.Errorf("massLink data changed: %s", out.Data)
	}
	if len(out.Placements) != 2 || out.Placements[0].Reason != reasonNotRequested || out.Placements[0].Placed ||
		out.Placements[1].Reason != "link not created: Wrong source" {
		t.Errorf("placements = %+v", out.Placements)
	}
	if out.PlacedCount != 0 || out.NotPlacedCount != 2 {
		t.Errorf("placedCount=%d notPlacedCount=%d, want 0/2", out.PlacedCount, out.NotPlacedCount)
	}
	if f.called("POST /graph_layers/") != 0 {
		t.Errorf("no layer request expected without layerId, got %v", f.calls)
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
	ab := map[string][]string{plA: {"11"}, plB: {"12"}}
	link := `{"data":` + linkJSON(plEdge, plA, plB) + `}`
	cases := []struct {
		name string
		fake layerFake

		wantPlaced       bool
		wantReason       string // substring
		wantSrc, wantTgt string // laIds of the create item; "" = no manage call expected
		wantDeleteLaID   any    // laId of an invisible row removed in the same request
	}{
		{
			name:       "both actors on the layer: placed with both laIds",
			fake:       layerFake{linkResp: link, nodeLaIDs: ab},
			wantPlaced: true, wantReason: reasonPlaced, wantSrc: "11", wantTgt: "12",
		},
		{
			name:       "backend answers with the existing link inverted: laIds follow the response",
			fake:       layerFake{linkResp: `{"error":false,"data":` + linkJSON(plEdge, plB, plA) + `}`, nodeLaIDs: ab},
			wantPlaced: true, wantReason: reasonPlaced, wantSrc: "12", wantTgt: "11",
		},
		{
			name:       "already placed between the same laIds: not placed again",
			fake:       layerFake{linkResp: link, nodeLaIDs: ab, edgeRows: map[string][]fakeEdgeRow{plEdge: {{"5", "11", "12"}}}},
			wantPlaced: true, wantReason: "not placed again",
		},
		{
			name:       "existing placement has no laIds (not drawn): replaced by a drawn one in one request",
			fake:       layerFake{linkResp: link, nodeLaIDs: ab, edgeRows: map[string][]fakeEdgeRow{plEdge: {{"5", "", ""}}}},
			wantPlaced: true, wantReason: reasonPlaced, wantSrc: "11", wantTgt: "12", wantDeleteLaID: float64(5),
		},
		{
			name:       "target not on the layer: link created, not placed",
			fake:       layerFake{linkResp: link, nodeLaIDs: map[string][]string{plA: {"11"}}},
			wantPlaced: false, wantReason: "target actor " + plB + " is not on layer " + plLayer,
		},
		{
			name:       "source placed twice: ambiguous, not placed",
			fake:       layerFake{linkResp: link, nodeLaIDs: map[string][]string{plA: {"11", "13"}, plB: {"12"}}},
			wantPlaced: false, wantReason: "placed 2 times on layer " + plLayer + " (laId 11, 13) — pass laIdSource explicitly",
		},
		{
			name:       "layer refuses the placement: reported, call still succeeds",
			fake:       layerFake{linkResp: link, nodeLaIDs: ab, manageFailOn: 1},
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
				LayerID   string         `json:"layerId"`
				Placement *linkPlacement `json:"placement"`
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
			var creates, deletes []map[string]any
			for _, it := range f.manageItems(t, 0) {
				if it["action"] == "create" {
					creates = append(creates, it)
				} else {
					deletes = append(deletes, it)
				}
			}
			if len(creates) != 1 {
				t.Fatalf("create items = %v, want one", creates)
			}
			data := creates[0]
			if data["id"] != plEdge || data["type"] != "edge" || data["laIdSource"] != tc.wantSrc || data["laIdTarget"] != tc.wantTgt {
				t.Errorf("edge item = %v, want id %s laIdSource %q laIdTarget %q (strings)", data, plEdge, tc.wantSrc, tc.wantTgt)
			}
			if _, has := data["position"]; has {
				t.Errorf("edge item must not carry a position: %v", data)
			}
			if tc.wantDeleteLaID == nil {
				if len(deletes) != 0 {
					t.Errorf("unexpected delete items: %v", deletes)
				}
			} else if len(deletes) != 1 || deletes[0]["laId"] != tc.wantDeleteLaID || deletes[0]["type"] != "edge" || deletes[0]["id"] != plEdge {
				t.Errorf("delete items = %v, want the invisible row laId %v of %s", deletes, tc.wantDeleteLaID, plEdge)
			} else if all := f.manageItems(t, 0); all[0]["action"] != "delete" || all[len(all)-1]["action"] != "create" {
				t.Errorf("item order = %v, want the delete BEFORE the create (the backend validates laIds from the last item naming the edge)", all)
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
	if len(f.manage) != 1 || len(f.manageItems(t, 0)) != 1 {
		t.Fatalf("manage requests = %v, want one request with exactly one edge (no duplicate line)", f.manage)
	}
	// A handful of lookups stays per element, asked once per actor.
	if n := f.called("POST /graph_layers/exist/"); n != 5 { // A, B, C nodes + the two edges
		t.Errorf("exist lookups = %d, want 5 (cached per actor and edge)", n)
	}
}

// chainFake builds a layer with n+1 actors in a chain and the mass_links answer
// for the n links between them. The first `drawn` links are already drawn, link
// `drawn` has a placement without laIds, and `extraEdges` unrelated edge
// placements pad the layer.
func chainFake(n, drawn, extraEdges int) (*layerFake, []any) {
	f := &layerFake{nodeLaIDs: map[string][]string{}, edgeRows: map[string][]fakeEdgeRow{}}
	actor := func(i int) string { return fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i) }
	edge := func(i int) string { return fmt.Sprintf("eeeeeeee-0000-0000-0000-%012d", i) }
	for i := 0; i <= n; i++ {
		f.nodeLaIDs[actor(i)] = []string{strconv.Itoa(100 + i)}
	}
	var links []any
	var resp []string
	for i := 0; i < n; i++ {
		links = append(links, map[string]any{"source": actor(i), "target": actor(i + 1)})
		resp = append(resp, `{"error":false,"data":`+linkJSON(edge(i), actor(i), actor(i+1))+`}`)
		switch {
		case i < drawn:
			f.edgeRows[edge(i)] = []fakeEdgeRow{{strconv.Itoa(500 + i), strconv.Itoa(100 + i), strconv.Itoa(101 + i)}}
		case i == drawn:
			f.edgeRows[edge(i)] = []fakeEdgeRow{{strconv.Itoa(500 + i), "", ""}}
		}
	}
	for i := 0; i < extraEdges; i++ {
		f.edgeRows[fmt.Sprintf("ffffffff-0000-0000-0000-%012d", i)] = []fakeEdgeRow{{strconv.Itoa(700 + i), "1", "2"}}
	}
	f.massLinkResp = `{"data":[` + strings.Join(resp, ",") + `]}`
	return f, links
}

// TestMassLinkFiftyLinksRequestBudget: 50 links on a layer are placed with a
// bounded number of requests (the layer is read page by page, not once per
// actor and edge), and the outcome is the same when that bulk read cannot be
// trusted and the tool falls back to per-element lookups.
func TestMassLinkFiftyLinksRequestBudget(t *testing.T) {
	const n, drawn = 50, 5
	check := func(t *testing.T, f *layerFake, links []any) {
		t.Helper()
		res := call(t, f.client(t), opByName(t, "massLink"), map[string]any{"links": links, "layerId": plLayer})
		var out struct {
			Placements     []linkPlacement `json:"placements"`
			PlacedCount    int             `json:"placedCount"`
			NotPlacedCount int             `json:"notPlacedCount"`
		}
		if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
			t.Fatalf("parse result: %v", err)
		}
		if out.PlacedCount != n || out.NotPlacedCount != 0 {
			t.Fatalf("placedCount=%d notPlacedCount=%d, want %d/0", out.PlacedCount, out.NotPlacedCount, n)
		}
		for i, p := range out.Placements {
			wantReason := reasonPlaced
			if i < drawn {
				wantReason = reasonAlreadyDrawn
			}
			if p.Reason != wantReason || p.LaIDSource != strconv.Itoa(100+i) || p.LaIDTarget != strconv.Itoa(101+i) {
				t.Fatalf("placements[%d] = %+v, want %q with laIds %d→%d", i, p, wantReason, 100+i, 101+i)
			}
		}
		if len(f.manage) != 1 {
			t.Fatalf("manage requests = %d, want 1", len(f.manage))
		}
		creates, deletes := 0, 0
		for _, it := range f.manageItems(t, 0) {
			if it["action"] == "create" {
				creates++
			} else {
				deletes++
			}
		}
		if creates != n-drawn || deletes != 1 {
			t.Errorf("manage items: %d creates, %d deletes; want %d creates and 1 delete of the undrawn row", creates, deletes, n-drawn)
		}
	}

	omitted := fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", 7)
	cases := []struct {
		name       string
		statsNodes int             // 0 = the true count (51)
		pageOmit   map[string]bool // rows the paginated read skips
		wantExist  int             // per-element lookups
	}{
		// Nodes come from 3 pages; every edge is still checked on its own — a
		// missed edge row would draw a second line.
		{name: "node read matches the counter: one lookup per edge only", wantExist: n},
		{name: "counter above the read: read not trusted", statsNodes: 60, wantExist: n + (n + 1)},
		{name: "counter BELOW the read: read not trusted either", statsNodes: 40, wantExist: n + (n + 1)},
		{name: "a row missing from the pages, counter true: read not trusted",
			pageOmit: map[string]bool{omitted: true}, wantExist: n + (n + 1)},
		{name: "a row missing from the pages AND the counter one short: the read passes the check, " +
			"but the actor it lacks is confirmed with exist — not reported as off the layer",
			statsNodes: 50, pageOmit: map[string]bool{omitted: true}, wantExist: n + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, links := chainFake(n, drawn, 55) // 51 nodes, 61 edge placements
			f.statsNodes, f.pageOmit = tc.statsNodes, tc.pageOmit
			check(t, f, links) // identical outcome in every case
			if got := f.called("POST /graph_layers/exist/"); got != tc.wantExist {
				t.Errorf("per-element lookups = %d, want %d", got, tc.wantExist)
			}
		})
	}

	// Budget for the normal case: edge_types + mass_links + stats + 3 node pages
	// + 50 edge lookups + manage = 57 — against ~150 with a lookup per actor too.
	f, links := chainFake(n, drawn, 55)
	check(t, f, links)
	if len(f.calls) > 60 {
		t.Errorf("%d requests for %d links, want at most 60", len(f.calls), n)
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
		wantDeleteLaID   any
		wantOnlyManage   bool // no lookup of any kind
	}{
		{
			name: "both laIds omitted: resolved from the layer", fake: layerFake{nodeLaIDs: onLayer, edges: edges},
			items: []any{edge(nil)}, wantSrc: "11", wantTgt: "12",
		},
		{
			name: "only laIdTarget omitted: the given one is kept", fake: layerFake{nodeLaIDs: onLayer, edges: edges},
			items: []any{edge(map[string]any{"laIdSource": "99"})}, wantSrc: "99", wantTgt: "12",
		},
		{
			name: "both given: forwarded untouched with no other request", fake: layerFake{edgeRows: map[string][]fakeEdgeRow{plEdge: {{"5", "", ""}}}},
			items: []any{edge(map[string]any{"laIdSource": float64(7), "laIdTarget": "8"})}, wantSrc: float64(7), wantTgt: "8", wantOnlyManage: true,
		},
		{
			name:    "endpoint already on the layer AND placed again by this call: ambiguous, rejected before anything is sent",
			fake:    layerFake{nodeLaIDs: onLayer, edges: edges, nextLaID: 70},
			items:   []any{node(plA), edge(nil)},
			wantErr: "its source actor " + plA + " is already on layer " + plLayer + " (laId 11) and is placed again by this call",
		},
		{
			name:  "edge has a placement without laIds: removed in the same request",
			fake:  layerFake{nodeLaIDs: onLayer, edges: edges, edgeRows: map[string][]fakeEdgeRow{plEdge: {{"5", "", ""}, {"6", "11", "12"}}}},
			items: []any{edge(nil)}, wantSrc: "11", wantTgt: "12", wantDeleteLaID: float64(5),
		},
		{
			name:    "caller already deletes that edge: no second delete",
			fake:    layerFake{nodeLaIDs: onLayer, edges: edges, edgeRows: map[string][]fakeEdgeRow{plEdge: {{"5", "", ""}}}},
			items:   []any{map[string]any{"action": "delete", "data": map[string]any{"id": plEdge, "type": "edge"}}, edge(nil)},
			wantSrc: "11", wantTgt: "12",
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
			name: "endpoint placed twice by this very call: rejected before anything is sent", fake: layerFake{nodeLaIDs: map[string][]string{plB: {"12"}}, edges: edges, nextLaID: 70},
			items:   []any{node(plA), node(plA), edge(nil)},
			wantErr: "its source actor " + plA + " is placed 2 times by this call",
		},
		{
			name: "unknown edge id (404): rejected", fake: layerFake{nodeLaIDs: onLayer},
			items:   []any{edge(nil)},
			wantErr: "is only drawn when placed with laIdSource and laIdTarget, and they could not be resolved: read link " + plEdge,
		},
		{
			name: "link not readable (403): rejected, naming the way out", fake: layerFake{nodeLaIDs: onLayer, edges: edges, linkGetCode: http.StatusForbidden},
			items:   []any{edge(nil)},
			wantErr: "and they could not be resolved: read link " + plEdge,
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
			if tc.wantSrc == nil {
				if n := len(f.calls); n != 1 {
					t.Errorf("requests = %v, want only the manage request", f.calls)
				}
				return
			}
			var cleanup []map[string]any
			for _, it := range f.manageItems(t, 0) {
				switch {
				case it["action"] == "create" && it["type"] == "edge":
					if it["laIdSource"] != tc.wantSrc || it["laIdTarget"] != tc.wantTgt {
						t.Errorf("edge forwarded with laIdSource=%v laIdTarget=%v, want %v / %v", it["laIdSource"], it["laIdTarget"], tc.wantSrc, tc.wantTgt)
					}
				case it["action"] == "delete" && it["laId"] != nil:
					cleanup = append(cleanup, it)
				}
			}
			if tc.wantDeleteLaID == nil && len(cleanup) != 0 {
				t.Errorf("unexpected cleanup deletes: %v", cleanup)
			}
			if tc.wantDeleteLaID != nil && (len(cleanup) != 1 || cleanup[0]["laId"] != tc.wantDeleteLaID) {
				t.Errorf("cleanup deletes = %v, want the undrawn row laId %v only", cleanup, tc.wantDeleteLaID)
			}
			if all := f.manageItems(t, 0); tc.wantDeleteLaID != nil && (all[0]["laId"] != tc.wantDeleteLaID || all[len(all)-1]["action"] != "create") {
				t.Errorf("item order = %v, want the cleanup delete BEFORE the edge create", all)
			}
			if tc.wantOnlyManage && len(f.calls) != 1 {
				t.Errorf("requests = %v, want only the manage request", f.calls)
			}
		})
	}
}

// TestManageLayerActorsNodesAndEdgesInOneCall: nodes and the edge between them
// in one call are sent as two requests — nodes first, then the edge with the
// laIds from the first response — and answered as one.
func TestManageLayerActorsNodesAndEdgesInOneCall(t *testing.T) {
	node := func(id string) map[string]any {
		return map[string]any{"action": "create", "data": map[string]any{"id": id, "type": "node", "position": map[string]any{"x": float64(0), "y": float64(0)}}}
	}
	items := func() []any {
		return []any{
			map[string]any{"action": "create", "data": map[string]any{"id": plEdge, "type": "edge"}},
			node(plA), node(plB),
			map[string]any{"action": "delete", "data": map[string]any{"id": plC, "type": "node", "laId": float64(3)}},
		}
	}
	edges := map[string][2]string{plEdge: {plA, plB}}

	t.Run("split and merged", func(t *testing.T) {
		f := &layerFake{edges: edges, nextLaID: 70}
		res := call(t, f.client(t), opByName(t, "manageLayerActors"), map[string]any{"actorId": plLayer, "items": items(), "withNum": true})
		if res.IsError {
			t.Fatalf("unexpected error: %q", resultText(t, res))
		}
		if len(f.manage) != 2 {
			t.Fatalf("manage requests = %d, want 2 (nodes, then edges)", len(f.manage))
		}
		first, second := f.manageItems(t, 0), f.manageItems(t, 1)
		if len(first) != 3 {
			t.Errorf("first request = %v, want the two nodes and the delete", first)
		}
		for _, it := range first {
			if it["type"] == "edge" && it["action"] == "create" {
				t.Errorf("an edge placement went out before its nodes: %v", it)
			}
		}
		if len(second) != 1 || second[0]["id"] != plEdge || second[0]["laIdSource"] != "70" || second[0]["laIdTarget"] != "71" {
			t.Errorf("second request = %v, want the edge with laIdSource 70 / laIdTarget 71 from nodesMap", second)
		}
		var out struct {
			Data struct {
				NodesMap []map[string]any `json:"nodesMap"`
				EdgesMap []map[string]any `json:"edgesMap"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
			t.Fatalf("parse result: %v", err)
		}
		if len(out.Data.NodesMap) != 2 || len(out.Data.EdgesMap) != 1 || out.Data.EdgesMap[0]["edgeId"] != plEdge {
			t.Errorf("merged result = %+v, want 2 nodesMap rows and the edge", out.Data)
		}
	})

	t.Run("one endpoint already on the layer", func(t *testing.T) {
		f := &layerFake{edges: edges, nextLaID: 70, nodeLaIDs: map[string][]string{plB: {"12"}}}
		res := call(t, f.client(t), opByName(t, "manageLayerActors"), map[string]any{"actorId": plLayer,
			"items": []any{node(plA), map[string]any{"action": "create", "data": map[string]any{"id": plEdge, "type": "edge"}}}})
		if res.IsError {
			t.Fatalf("unexpected error: %q", resultText(t, res))
		}
		second := f.manageItems(t, 1)
		if len(second) != 1 || second[0]["laIdSource"] != "70" || second[0]["laIdTarget"] != "12" {
			t.Errorf("edge = %v, want laIdSource 70 (new node) / laIdTarget 12 (existing)", second)
		}
	})

	t.Run("nodes request fails: nothing else is sent", func(t *testing.T) {
		f := &layerFake{edges: edges, nextLaID: 70, manageFailOn: 1}
		res := call(t, f.client(t), opByName(t, "manageLayerActors"), map[string]any{"actorId": plLayer, "items": items()})
		if !res.IsError || !strings.Contains(resultText(t, res), "placing the nodes (first of two requests; nothing was changed)") {
			t.Errorf("got %q", resultText(t, res))
		}
		if len(f.manage) != 1 {
			t.Errorf("manage requests = %d, want 1", len(f.manage))
		}
	})

	t.Run("edges request fails: the error says the nodes were applied", func(t *testing.T) {
		f := &layerFake{edges: edges, nextLaID: 70, manageFailOn: 2}
		res := call(t, f.client(t), opByName(t, "manageLayerActors"), map[string]any{"actorId": plLayer, "items": items()})
		text := resultText(t, res)
		if !res.IsError || !strings.Contains(text, "WERE applied") || !strings.Contains(text, plA) || !strings.Contains(text, "retry only the edge items") {
			t.Errorf("got %q", text)
		}
	})

	t.Run("no laId in the nodes response: edge not sent, error says what happened", func(t *testing.T) {
		f := &layerFake{edges: edges} // nextLaID 0 → empty nodesMap
		res := call(t, f.client(t), opByName(t, "manageLayerActors"), map[string]any{"actorId": plLayer, "items": items()})
		if !res.IsError || !strings.Contains(resultText(t, res), "were applied, but edge "+plEdge+" was NOT placed") {
			t.Errorf("got %q", resultText(t, res))
		}
		if len(f.manage) != 1 {
			t.Errorf("manage requests = %d, want 1 (the edge must not go out without laIds)", len(f.manage))
		}
	})
}

// TestCreateLinkLayerIDHiddenInActorMode: an actor session links FROM its actor
// and nothing more — layerId is not in the schema and is ignored if sent, on
// both the dedicated per-actor server and the unified server's ctx-driven mode.
func TestCreateLinkLayerIDHiddenInActorMode(t *testing.T) {
	const actor = "aaaaaaaa-0000-0000-0000-0000000000ac"
	args := func() map[string]any {
		return map[string]any{"source": plC, "target": plB, "layerId": plLayer}
	}
	assertNoLayerWrite := func(t *testing.T, f *layerFake, res *mcp.CallToolResult) {
		t.Helper()
		if res.IsError {
			t.Fatalf("unexpected error: %q", resultText(t, res))
		}
		if n := f.called("POST /graph_layers/") + f.called("GET /graph_layers/"); n != 0 {
			t.Errorf("actor mode touched a layer: %v", f.calls)
		}
		body, _ := f.link[0].(map[string]any)
		if body["source"] != actor {
			t.Errorf("source = %v, want the bound actor", body["source"])
		}
		text := resultText(t, res)
		if !strings.Contains(text, `"placed":false`) || !strings.Contains(text, reasonNotDrawnActorMode) {
			t.Errorf("result = %q, want placed:false with the actor-mode reason", text)
		}
		// The reason must not point at anything an actor session does not have.
		for _, absent := range []string{"layerId", "manageLayerActors"} {
			if strings.Contains(text, absent) {
				t.Errorf("actor-mode result names %q: %s", absent, text)
			}
		}
	}
	link := `{"data":` + linkJSON(plEdge, actor, plB) + `}`
	onLayer := map[string][]string{actor: {"11"}, plB: {"12"}}

	t.Run("per-actor server", func(t *testing.T) {
		f := &layerFake{linkResp: link, nodeLaIDs: onLayer}
		s := server.NewMCPServer("simulator", "test")
		BuildActorScoped(s, f.client(t), actor)
		tool := s.ListTools()["createLink"]
		if _, has := tool.Tool.InputSchema.Properties["layerId"]; has {
			t.Error("layerId is in the per-actor createLink schema")
		}
		var req mcp.CallToolRequest
		req.Params.Name, req.Params.Arguments = "createLink", args()
		res, err := tool.Handler(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		assertNoLayerWrite(t, f, res)
	})

	t.Run("unified server, actor id on ctx", func(t *testing.T) {
		f := &layerFake{linkResp: link, nodeLaIDs: onLayer}
		s := server.NewMCPServer("simulator", "test")
		BuildUnified(s, f.client(t), true)
		tool := s.ListTools()["createLink"]
		ctx := apiclient.WithActorID(context.Background(), actor)
		filtered := ActorToolFilter(ctx, []mcp.Tool{tool.Tool})
		if len(filtered) != 1 {
			t.Fatalf("createLink not exposed in actor mode: %v", filtered)
		}
		if _, has := filtered[0].InputSchema.Properties["layerId"]; has {
			t.Error("layerId is in the actor-mode createLink schema")
		}
		var req mcp.CallToolRequest
		req.Params.Name, req.Params.Arguments = "createLink", args()
		res, err := tool.Handler(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		assertNoLayerWrite(t, f, res)

		// Outside actor mode the same registration still honours layerId.
		f2 := &layerFake{linkResp: `{"data":` + linkJSON(plEdge, plC, plB) + `}`, nodeLaIDs: map[string][]string{plC: {"11"}, plB: {"12"}}}
		s2 := server.NewMCPServer("simulator", "test")
		BuildUnified(s2, f2.client(t), true)
		req.Params.Arguments = args()
		res, err = s2.ListTools()["createLink"].Handler(context.Background(), req)
		if err != nil || !strings.Contains(resultText(t, res), `"placed":true`) {
			t.Errorf("workspace mode: err=%v result=%q, want placed:true", err, resultText(t, res))
		}
	})
}

// TestOperationHooksOnFailure: a failed request is reported as the error it is —
// Finish does not run, and Fail may add what the caller needs to know.
func TestOperationHooksOnFailure(t *testing.T) {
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
		},
		Fail: func(_ map[string]any, err error) error { return fmt.Errorf("half done: %w", err) },
	}
	res := call(t, c, op, map[string]any{})
	if !res.IsError || ran || !strings.Contains(resultText(t, res), "half done: ") {
		t.Errorf("isError=%v finishRan=%v text=%q", res.IsError, ran, resultText(t, res))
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
