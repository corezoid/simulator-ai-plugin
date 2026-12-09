package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// UUIDs of actors already known to the server in these tests.
const (
	peLayer = "44444444-4444-4444-4444-444444444444"
	peA     = "aaaaaaaa-0000-0000-0000-000000000001"
	peB     = "aaaaaaaa-0000-0000-0000-000000000002"
	peC     = "aaaaaaaa-0000-0000-0000-000000000003"
	peEdge  = "eeeeeeee-0000-0000-0000-000000000001"
)

// pushFake is a scriptable pong-server for pushGraph tests.
type pushFake struct {
	// nodes / edges answer the paginated layer reads (first page; later pages are empty).
	nodes, edges string
	// nodesMapLaID, when non-zero, makes the manage endpoint answer with a
	// nodesMap that numbers placed nodes from this value. Zero = no nodesMap.
	nodesMapLaID int
	// linkResp is the mass_links response; default is a plain success.
	linkResp string

	nodeReads  int
	manage     [][]manageLayerItem
	linkBodies []string
}

func (f *pushFake) serve(t *testing.T) *GraphSyncer {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/graph_layers/paginated/"):
			isEdges := r.URL.Query().Get("type") == "edges"
			if r.URL.Query().Get("offset") != "0" {
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			if !isEdges {
				f.nodeReads++ // one per walk of the node list
			}
			page := f.nodes
			if isEdges {
				page = f.edges
			}
			_, _ = w.Write([]byte(`{"data":[` + page + `]}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/graph_layers/actors/"):
			var items []manageLayerItem
			_ = json.Unmarshal(b, &items)
			f.manage = append(f.manage, items)
			if f.nodesMapLaID == 0 {
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			var rows []string
			for _, it := range items {
				if it.Action == "create" && it.Data.Type == "node" {
					// laId as a string: pg returns bigint ids that way.
					rows = append(rows, fmt.Sprintf(`{"laId":"%d","actorId":%q,"position":{"x":0,"y":0}}`,
						f.nodesMapLaID+len(rows), it.Data.ID))
				}
			}
			_, _ = w.Write([]byte(`{"data":{"nodesMap":[` + strings.Join(rows, ",") + `],"edgesMap":[]}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actors/mass_links/"):
			f.linkBodies = append(f.linkBodies, string(b))
			resp := f.linkResp
			if resp == "" {
				resp = `{"data":[{"error":false,"data":{"id":"` + peEdge + `"}}]}`
			}
			_, _ = w.Write([]byte(resp))
		case strings.Contains(r.URL.Path, "/edge_types/"):
			_, _ = w.Write([]byte(`{"data":[{"id":612,"name":"hierarchy"}]}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/forms/"):
			_, _ = w.Write([]byte(`{"data":{"form":{"sections":[]}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"id":"x","formId":5}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return newGraphSyncer(srv.URL, "t", t.Name())
}

// edgeItems returns every edge item with the given action the fake received.
func (f *pushFake) edgeItems(action string) []manageLayerItem {
	var out []manageLayerItem
	for _, batch := range f.manage {
		for _, it := range batch {
			if it.Data.Type == "edge" && it.Action == action {
				out = append(out, it)
			}
		}
	}
	return out
}

func hasWarning(warnings []string, sub string) bool {
	for _, w := range warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// TestPushGraphTakesLaIDsFromNodesMap: the laIds of freshly placed nodes come
// from the manage response, so the edge is placed with both laIds and the layer
// is not re-read (the re-read is what could lag and yield laId 0).
func TestPushGraphTakesLaIDsFromNodesMap(t *testing.T) {
	f := &pushFake{nodesMapLaID: 70}
	s := f.serve(t)
	g := GraphFile{LayerID: peLayer,
		Actors: []GraphActor{{ID: peA, Title: "A"}, {ID: peB, Title: "B"}},
		Edges:  []GraphEdge{{Source: peA, Target: peB}}}
	res, err := s.pushGraph(context.Background(), g, peLayer)
	if err != nil {
		t.Fatalf("pushGraph: %v", err)
	}
	if f.nodeReads != 1 {
		t.Errorf("layer nodes read %d times, want 1 (no re-read when nodesMap has the laIds)", f.nodeReads)
	}
	edges := f.edgeItems("create")
	if len(edges) != 1 {
		t.Fatalf("edge placements = %d, want 1 (%+v)", len(edges), f.manage)
	}
	if edges[0].Data.ID != peEdge || edges[0].Data.LaIDSrc != 70 || edges[0].Data.LaIDTgt != 71 {
		t.Errorf("edge placed as %+v, want id %s laIdSource 70 laIdTarget 71", edges[0].Data, peEdge)
	}
	if res.EdgesCreated != 1 || res.EdgesNotPlaced != 0 || len(res.Warnings) != 0 {
		t.Errorf("created=%d notPlaced=%d warnings=%v, want 1/0/none", res.EdgesCreated, res.EdgesNotPlaced, res.Warnings)
	}
}

// TestPushGraphEdgePlacement is the table for the edge-placement branches.
func TestPushGraphEdgePlacement(t *testing.T) {
	onLayer := func(id string, la int) string { return fmt.Sprintf(`{"id":%q,"laId":%d}`, id, la) }
	cases := []struct {
		name string
		fake pushFake
		file GraphFile

		wantSrc, wantTgt int // laIds of the single edge placement; 0/0 = no placement expected
		wantNodeReads    int
		wantNotPlaced    int
		wantWarning      string
	}{
		{
			name:    "existing nodes: laIds from the first read, no re-read",
			fake:    pushFake{nodes: onLayer(peA, 11) + "," + onLayer(peB, 12)},
			file:    GraphFile{Actors: []GraphActor{{ID: peA}, {ID: peB}}, Edges: []GraphEdge{{Source: peA, Target: peB}}},
			wantSrc: 11, wantTgt: 12, wantNodeReads: 1,
		},
		{
			name:    "no nodesMap and the fallback re-read lacks the new node: warned, not lost silently",
			fake:    pushFake{nodes: onLayer(peA, 11) + "," + onLayer(peB, 12)},
			file:    GraphFile{Actors: []GraphActor{{ID: peA}, {ID: peB}, {ID: peC}}, Edges: []GraphEdge{{Source: peA, Target: peC}}},
			wantSrc: 0, wantTgt: 0, wantNodeReads: 2, wantNotPlaced: 1,
			wantWarning: "1 edge(s) were created as links but are NOT drawn on the layer",
		},
		{
			name: "endpoint not in the file and not on the layer: link created, not placed, warned",
			fake: pushFake{nodes: onLayer(peA, 11) + "," + onLayer(peB, 12)},
			file: GraphFile{Actors: []GraphActor{{ID: peA}, {ID: peB}},
				Edges: []GraphEdge{{Source: peA, Target: peB}, {Source: peA, Target: peC}}},
			wantSrc: 11, wantTgt: 12, wantNodeReads: 2, wantNotPlaced: 1,
			wantWarning: peA + "→" + peC + " (target not on the layer)",
		},
		{
			name: "backend returns the existing link inverted: laIds follow the link's own direction",
			fake: pushFake{nodes: onLayer(peA, 11) + "," + onLayer(peB, 12),
				linkResp: `{"data":[{"error":false,"data":{"id":"` + peEdge + `","source":"` + peB + `","target":"` + peA + `"}}]}`},
			file:    GraphFile{Actors: []GraphActor{{ID: peA}, {ID: peB}}, Edges: []GraphEdge{{Source: peA, Target: peB}}},
			wantSrc: 12, wantTgt: 11, wantNodeReads: 1,
		},
		{
			name: "edge listed twice in the file is placed once",
			fake: pushFake{nodes: onLayer(peA, 11) + "," + onLayer(peB, 12)},
			file: GraphFile{Actors: []GraphActor{{ID: peA}, {ID: peB}},
				Edges: []GraphEdge{{Source: peA, Target: peB}, {Source: peA, Target: peB}}},
			wantSrc: 11, wantTgt: 12, wantNodeReads: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fake
			s := f.serve(t)
			tc.file.LayerID = peLayer
			res, err := s.pushGraph(context.Background(), tc.file, peLayer)
			if err != nil {
				t.Fatalf("pushGraph: %v", err)
			}
			edges := f.edgeItems("create")
			if tc.wantSrc == 0 {
				if len(edges) != 0 {
					t.Errorf("unexpected edge placement: %+v", edges)
				}
			} else {
				if len(edges) != 1 {
					t.Fatalf("edge placements = %d, want 1 (%+v)", len(edges), edges)
				}
				if edges[0].Data.LaIDSrc != tc.wantSrc || edges[0].Data.LaIDTgt != tc.wantTgt {
					t.Errorf("edge laIds = %d→%d, want %d→%d", edges[0].Data.LaIDSrc, edges[0].Data.LaIDTgt, tc.wantSrc, tc.wantTgt)
				}
			}
			for _, e := range edges {
				if e.Data.LaIDSrc == 0 || e.Data.LaIDTgt == 0 {
					t.Errorf("edge forwarded without both laIds (stored invisible): %+v", e.Data)
				}
			}
			if f.nodeReads != tc.wantNodeReads {
				t.Errorf("layer nodes read %d times, want %d", f.nodeReads, tc.wantNodeReads)
			}
			if res.EdgesNotPlaced != tc.wantNotPlaced {
				t.Errorf("EdgesNotPlaced = %d, want %d", res.EdgesNotPlaced, tc.wantNotPlaced)
			}
			if tc.wantWarning != "" && !hasWarning(res.Warnings, tc.wantWarning) {
				t.Errorf("warnings %q lack %q", res.Warnings, tc.wantWarning)
			}
			if tc.wantWarning == "" && len(res.Warnings) != 0 {
				t.Errorf("unexpected warnings: %q", res.Warnings)
			}
		})
	}
}

// TestPushGraphWarnsOnActorsWithoutEdges: a full-sync file with two or more
// actors and no edges is reported; a partial file is not.
func TestPushGraphWarnsOnActorsWithoutEdges(t *testing.T) {
	const want = "2 actors and no edges"
	cases := []struct {
		name   string
		actors []GraphActor
		warn   bool
	}{
		{"two actors, no edges", []GraphActor{{ID: peA}, {ID: peB}}, true},
		{"one actor", []GraphActor{{ID: peA}}, false},
		{"partial update of two actors", []GraphActor{{ID: peA, Action: "upd"}, {ID: peB, Action: "upd"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &pushFake{}
			res, err := f.serve(t).pushGraph(context.Background(), GraphFile{LayerID: peLayer, Actors: tc.actors}, peLayer)
			if err != nil {
				t.Fatalf("pushGraph: %v", err)
			}
			if got := hasWarning(res.Warnings, want); got != tc.warn {
				t.Errorf("warning present = %v, want %v (warnings: %q)", got, tc.warn, res.Warnings)
			}
		})
	}
}

// TestParseGraphFileUnknownKeys: unknown top-level keys are recorded, not fatal.
func TestParseGraphFileUnknownKeys(t *testing.T) {
	cases := []struct {
		name, yaml string
		unknown    []string
		hasEdges   bool
		edges      int
	}{
		{"canonical", "layerId: l\nactors: []\nedges:\n  - {source: a, target: b}\n", nil, true, 1},
		{"links instead of edges", "layerId: l\nactors: []\nlinks:\n  - {source: a, target: b}\n", []string{"links"}, false, 0},
		{"several unknown keys, sorted", "zeta: 1\nlayerId: l\nalpha: 2\nedges: []\n", []string{"alpha", "zeta"}, true, 0},
		{"no edges key at all", "layerId: l\nactors: []\n", nil, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := parseGraphFile([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("parseGraphFile: %v", err)
			}
			if strings.Join(g.unknownKeys, ",") != strings.Join(tc.unknown, ",") {
				t.Errorf("unknownKeys = %v, want %v", g.unknownKeys, tc.unknown)
			}
			if g.hasEdgesKey != tc.hasEdges || len(g.Edges) != tc.edges {
				t.Errorf("hasEdgesKey=%v edges=%d, want %v/%d", g.hasEdgesKey, len(g.Edges), tc.hasEdges, tc.edges)
			}
		})
	}
	if _, err := parseGraphFile([]byte("actors: [")); err == nil {
		t.Error("malformed YAML must still fail")
	}
}

// TestMarshalGraphFileKeepsUnknownKeys: the write-back after a push must not
// drop the user's `links:` block — it is the edge list they have to rename.
func TestMarshalGraphFileKeepsUnknownKeys(t *testing.T) {
	g, err := parseGraphFile([]byte("layerId: l\nactors:\n  - {id: a, title: A}\nlinks:\n  - {source: a, target: b}\n"))
	if err != nil {
		t.Fatalf("parseGraphFile: %v", err)
	}
	g.Actors[0].ID = "server-uuid" // what a push does to the file
	out, err := marshalGraphFile(&g)
	if err != nil {
		t.Fatalf("marshalGraphFile: %v", err)
	}
	again, err := parseGraphFile(out)
	if err != nil {
		t.Fatalf("re-parse %q: %v", out, err)
	}
	if again.LayerID != "l" || len(again.Actors) != 1 || again.Actors[0].ID != "server-uuid" {
		t.Errorf("known keys not round-tripped: %+v", again)
	}
	if strings.Join(again.unknownKeys, ",") != "links" || !strings.Contains(string(out), "source: a") {
		t.Errorf("links block lost on write-back:\n%s", out)
	}

	plain := GraphFile{LayerID: "l"}
	want, _ := yaml.Marshal(&plain)
	if got, _ := marshalGraphFile(&plain); string(got) != string(want) {
		t.Errorf("a file without unknown keys must render exactly as before:\n%s\nvs\n%s", got, want)
	}
}

// TestPushGraphUnknownKeyKeepsLayerEdges: a full-sync file that spells the edge
// list `links:` must warn and must NOT delete the layer's existing edges, while a
// canonical file with an empty edge list still does.
func TestPushGraphUnknownKeyKeepsLayerEdges(t *testing.T) {
	nodes := fmt.Sprintf(`{"id":%q,"laId":11},{"id":%q,"laId":12}`, peA, peB)
	edges := fmt.Sprintf(`{"id":%q,"laId":5,"source":%q,"target":%q,"laIdSource":11,"laIdTarget":12}`, peEdge, peA, peB)
	actors := "actors:\n  - {id: " + peA + "}\n  - {id: " + peB + "}\n"
	cases := []struct {
		name, yaml  string
		wantDeleted int
		wantWarning string
	}{
		{"links: instead of edges:", "layerId: " + peLayer + "\n" + actors + "links:\n  - {source: " + peA + ", target: " + peB + "}\n",
			0, "unknown top-level key(s) ignored: links"},
		{"edges: [] deletes as before", "layerId: " + peLayer + "\n" + actors + "edges: []\n", 1, ""},
		{"no edges key at all: edges are not managed by the file", "layerId: " + peLayer + "\n" + actors,
			0, "the file has no `edges:` key, so the layer's 1 existing edge placement(s) were left untouched"},
		{"unknown key next to a real edges list stays authoritative", "layerId: " + peLayer + "\n" + actors + "notes: hi\nedges: []\n",
			1, "unknown top-level key(s) ignored: notes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := parseGraphFile([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("parseGraphFile: %v", err)
			}
			f := &pushFake{nodes: nodes, edges: edges}
			res, err := f.serve(t).pushGraph(context.Background(), g, peLayer)
			if err != nil {
				t.Fatalf("pushGraph: %v", err)
			}
			if got := len(f.edgeItems("delete")); got != tc.wantDeleted || res.EdgesDeleted != tc.wantDeleted {
				t.Errorf("edge deletes sent=%d counted=%d, want %d", got, res.EdgesDeleted, tc.wantDeleted)
			}
			if tc.wantWarning != "" && !hasWarning(res.Warnings, tc.wantWarning) {
				t.Errorf("warnings %q lack %q", res.Warnings, tc.wantWarning)
			}
			// The layer's edges were kept, so they do connect the actors: the
			// "nothing connects them" warning would contradict the one above.
			if kept := tc.wantDeleted == 0; kept == hasWarning(res.Warnings, "nothing connects them") {
				t.Errorf("edges kept = %v, but warnings are %q", kept, res.Warnings)
			}
			if len(f.linkBodies) != 0 {
				t.Errorf("no link should be created, got %v", f.linkBodies)
			}
		})
	}
}

// TestCreateEdgeLinkReportsInversion covers the direction check on its own.
func TestCreateEdgeLinkReportsInversion(t *testing.T) {
	cases := []struct {
		name, resp string
		inverted   bool
	}{
		{"same direction", `{"data":[{"error":false,"data":{"id":"e","source":"s","target":"t"}}]}`, false},
		{"inverted existing link", `{"data":[{"error":false,"data":{"id":"e","source":"t","target":"s"}}]}`, true},
		{"no endpoints echoed", `{"data":[{"error":false,"data":{"id":"e"}}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := massLinkStub(t, tc.resp)
			id, inverted, err := s.createEdgeLink(context.Background(), "s", "t")
			if err != nil || id != "e" {
				t.Fatalf("id=%q err=%v", id, err)
			}
			if inverted != tc.inverted {
				t.Errorf("inverted = %v, want %v", inverted, tc.inverted)
			}
		})
	}
}

// TestMarshalGraphFileKeepsMissingEdgesKey: a file pushed without an `edges:`
// key must not be written back with `edges: []` — the next push would read
// that as "remove every edge on the layer".
func TestMarshalGraphFileKeepsMissingEdgesKey(t *testing.T) {
	cases := []struct {
		name, yaml string
		wantKey    bool
	}{
		{"no edges key", "layerId: l\nactors:\n  - {id: a, title: A}\n", false},
		{"explicit empty list", "layerId: l\nactors: []\nedges: []\n", true},
		{"edges listed", "layerId: l\nactors: []\nedges:\n  - {source: a, target: b}\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := parseGraphFile([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("parseGraphFile: %v", err)
			}
			out, err := marshalGraphFile(&g)
			if err != nil {
				t.Fatalf("marshalGraphFile: %v", err)
			}
			if got := strings.Contains(string(out), "edges:"); got != tc.wantKey {
				t.Errorf("edges key written = %v, want %v:\n%s", got, tc.wantKey, out)
			}
			again, err := parseGraphFile(out)
			if err != nil || again.managesEdges() != g.managesEdges() {
				t.Errorf("round trip changed managesEdges (%v → %v, err %v)", g.managesEdges(), again.managesEdges(), err)
			}
		})
	}
	// A graph built in code (not parsed from a file) keeps managing edges.
	if g := (GraphFile{LayerID: "l"}); !g.managesEdges() {
		t.Error("a programmatic GraphFile must stay authoritative for edges")
	}
}

// TestPushGraphPlacesManyEdgesAcrossBatches: more than one manage-layer batch
// (50 items) of edges — every one of them carries both laIds.
func TestPushGraphPlacesManyEdgesAcrossBatches(t *testing.T) {
	const n = 60
	actor := func(i int) string { return fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i) }
	var nodes []string
	g := GraphFile{LayerID: peLayer}
	for i := 0; i <= n; i++ {
		nodes = append(nodes, fmt.Sprintf(`{"id":%q,"laId":%d}`, actor(i), 100+i))
		g.Actors = append(g.Actors, GraphActor{ID: actor(i)})
		if i < n {
			g.Edges = append(g.Edges, GraphEdge{Source: actor(i), Target: actor(i + 1)})
		}
	}
	f := &pushFake{nodes: strings.Join(nodes, ",")}
	res, err := f.serve(t).pushGraph(context.Background(), g, peLayer)
	if err != nil {
		t.Fatalf("pushGraph: %v", err)
	}
	if len(f.manage) != 2 || len(f.manage[0]) != 50 || len(f.manage[1]) != n-50 {
		t.Fatalf("manage batches = %d (sizes differ from 50 + %d)", len(f.manage), n-50)
	}
	edges := f.edgeItems("create")
	if len(edges) != n || res.EdgesCreated != n || res.EdgesNotPlaced != 0 {
		t.Fatalf("placed %d edges, counted %d, not placed %d; want %d/%d/0", len(edges), res.EdgesCreated, res.EdgesNotPlaced, n, n)
	}
	seen := map[[2]int]bool{}
	for _, e := range edges {
		if e.Data.LaIDSrc == 0 || e.Data.LaIDTgt != e.Data.LaIDSrc+1 {
			t.Errorf("edge laIds = %d→%d, want consecutive node placements", e.Data.LaIDSrc, e.Data.LaIDTgt)
		}
		seen[[2]int{e.Data.LaIDSrc, e.Data.LaIDTgt}] = true
	}
	if len(seen) != n {
		t.Errorf("%d distinct placements, want %d", len(seen), n)
	}
	if f.nodeReads != 1 {
		t.Errorf("layer nodes read %d times, want 1", f.nodeReads)
	}
}
